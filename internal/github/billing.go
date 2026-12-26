package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/httpx"
)

const (
	// billingRunsPerPage keeps one workflow-runs page under the client's 1 MiB
	// response cap. A run object is ~15 KB (it embeds repository and
	// head_repository), so 100 runs is ~1.5 MB and is truncated mid-JSON.
	billingRunsPerPage = 25
	// maxBillingRunsPages keeps the historical 300-run reach per repository.
	maxBillingRunsPages = 12
	// maxBillingJobsPages bounds one run's job listing (100 per page). A
	// matrix is capped at 256 jobs, so re-run attempts fit in a few pages.
	maxBillingJobsPages = 10
)

// IsBillingExhaustedError reports whether err indicates GitHub Actions billing
// or included minutes are exhausted for the account.
func IsBillingExhaustedError(err error) bool {
	if err == nil {
		return false
	}
	var status *StatusError
	if errors.As(err, &status) {
		if status.Code == http.StatusPaymentRequired {
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"spending limit",
		"payments have failed",
		"out of minutes",
		"billing limit",
		"account has been locked",
		"actions minutes",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// GetActionsBillingUsage queries GitHub's enhanced billing usage report for a
// personal user account using the provided PAT and returns (grossUSD, netUSD)
// of Actions compute minutes used by non-public repositories this month.
func (c *Client) GetActionsBillingUsage(ctx context.Context, user string, year, month int, token string) (float64, float64, error) {
	user = strings.TrimSpace(user)
	token = strings.TrimSpace(token)
	if user == "" {
		return 0, 0, errors.New("billing user is required")
	}
	if token == "" {
		return 0, 0, errors.New("billing token is required")
	}

	endpoint := fmt.Sprintf("%s/users/%s/settings/billing/usage?year=%d&month=%d",
		strings.TrimRight(c.baseURL, "/"), url.PathEscape(user), year, month)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "unified-ephemeral-runner-broker")

	httpClient := c.http
	if httpClient == nil {
		httpClient = httpx.New(httpx.Options{Timeout: 15 * time.Second})
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	c.apiCalls.Add(1)
	c.recordRateLimit(resp.Header)

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return 0, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return 0, 0, &StatusError{Code: resp.StatusCode, Message: strings.TrimSpace(string(body))}
	}

	var report struct {
		UsageItems []struct {
			Product        string  `json:"product"`
			UnitType       string  `json:"unitType"`
			RepositoryName string  `json:"repositoryName"`
			GrossAmount    float64 `json:"grossAmount"`
			NetAmount      float64 `json:"netAmount"`
		} `json:"usageItems"`
	}
	if err := json.Unmarshal(body, &report); err != nil {
		return 0, 0, err
	}

	visibility := map[string]bool{}
	var gross, net float64
	for _, item := range report.UsageItems {
		if !strings.EqualFold(strings.TrimSpace(item.Product), "actions") {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(item.UnitType), "minutes") {
			continue
		}
		repo := strings.TrimSpace(item.RepositoryName)
		if repo != "" {
			if !strings.Contains(repo, "/") {
				repo = user + "/" + repo
			}
			private, seen := visibility[repo]
			if !seen {
				priv, err := c.RepositoryIsPrivate(ctx, repo)
				// On lookup error, assume private so we don't undercount.
				private = err != nil || priv
				visibility[repo] = private
			}
			if !private {
				continue
			}
		}
		gross += item.GrossAmount
		net += item.NetAmount
	}
	return gross, net, nil
}

// MonthlyHostedMinutes estimates GitHub-hosted Actions minutes consumed by
// repository since monthStart using the broker's existing GitHub App client.
func (c *Client) MonthlyHostedMinutes(ctx context.Context, repository string, monthStart, now time.Time) (float64, error) {
	base, err := repositoryPath(repository)
	if err != nil {
		return 0, err
	}
	since := monthStart.UTC().Format("2006-01-02")
	var totalMinutes float64

	for page := 1; page <= maxBillingRunsPages; page++ {
		var runsResp struct {
			WorkflowRuns []struct {
				ID         int64  `json:"id"`
				Conclusion string `json:"conclusion"`
			} `json:"workflow_runs"`
		}
		path := fmt.Sprintf("%s/actions/runs?created=>=%s&per_page=%d&page=%d", base, url.QueryEscape(since), billingRunsPerPage, page)
		if err := c.do(ctx, http.MethodGet, path, nil, &runsResp, http.StatusOK); err != nil {
			return totalMinutes, err
		}
		for _, run := range runsResp.WorkflowRuns {
			if strings.EqualFold(run.Conclusion, "skipped") {
				continue
			}
			mins, err := c.runHostedMinutes(ctx, base, run.ID, now)
			totalMinutes += mins
			if err != nil {
				return totalMinutes, err
			}
		}
		if len(runsResp.WorkflowRuns) < billingRunsPerPage {
			break
		}
	}
	return totalMinutes, nil
}

// runHostedMinutes returns billable GitHub-hosted minutes for every job of
// one workflow run, across all attempts. GitHub bills each job rounded up to
// the next whole minute, and the jobs endpoint defaults to the latest attempt
// only (filter=latest), so earlier attempts must be requested explicitly.
func (c *Client) runHostedMinutes(ctx context.Context, base string, runID int64, now time.Time) (float64, error) {
	var total float64
	seen := 0
	for page := 1; page <= maxBillingJobsPages; page++ {
		var jobsResp struct {
			TotalCount int `json:"total_count"`
			Jobs       []struct {
				RunnerName  string    `json:"runner_name"`
				StartedAt   time.Time `json:"started_at"`
				CompletedAt time.Time `json:"completed_at"`
			} `json:"jobs"`
		}
		jobsPath := fmt.Sprintf("%s/actions/runs/%d/jobs?filter=all&per_page=100&page=%d", base, runID, page)
		if err := c.do(ctx, http.MethodGet, jobsPath, nil, &jobsResp, http.StatusOK); err != nil {
			return total, err
		}
		for _, job := range jobsResp.Jobs {
			if !strings.HasPrefix(job.RunnerName, "GitHub Actions") || job.StartedAt.IsZero() {
				continue
			}
			end := job.CompletedAt
			if end.IsZero() {
				end = now
			}
			if d := end.Sub(job.StartedAt); d > 0 {
				total += math.Ceil(d.Minutes())
			}
		}
		seen += len(jobsResp.Jobs)
		if len(jobsResp.Jobs) < 100 || (jobsResp.TotalCount > 0 && seen >= jobsResp.TotalCount) {
			break
		}
	}
	return total, nil
}
