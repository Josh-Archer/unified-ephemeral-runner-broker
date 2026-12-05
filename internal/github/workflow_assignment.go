package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

var jobUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// WorkflowJobAssignmentID reads the Actions check linked by the admitted job.
// Never attach the installation credential to a URL supplied by a job response.
func (c *Client) WorkflowJobAssignmentID(ctx context.Context, repository string, jobID int64) (string, error) {
	job, err := c.GetWorkflowJob(ctx, repository, jobID)
	if err != nil {
		return "", err
	}
	base, err := repositoryPath(repository)
	if err != nil {
		return "", err
	}
	prefix := base + "/check-runs/"
	suffix, ok := strings.CutPrefix(job.CheckRunURL, c.baseURL+prefix)
	checkID, err := strconv.ParseInt(suffix, 10, 64)
	if !ok || err != nil || checkID <= 0 || strconv.FormatInt(checkID, 10) != suffix || job.ID != jobID || job.Status != "queued" || job.RunAttempt != 1 || job.HeadSHA == "" || job.Name == "" {
		return "", errors.New("queued job has no matching check run")
	}
	var check struct {
		ID         int64  `json:"id"`
		ExternalID string `json:"external_id"`
		HeadSHA    string `json:"head_sha"`
		Name       string `json:"name"`
		App        struct {
			Slug string `json:"slug"`
		} `json:"app"`
	}
	if err := c.do(ctx, http.MethodGet, prefix+suffix, nil, &check, http.StatusOK); err != nil {
		return "", fmt.Errorf("read assigned workflow check: %w", err)
	}
	if check.ID != checkID || check.App.Slug != "github-actions" || check.HeadSHA != job.HeadSHA || check.Name != job.Name || !jobUUID.MatchString(check.ExternalID) || check.ExternalID == "00000000-0000-0000-0000-000000000000" {
		return "", errors.New("Actions check has no verifiable assignment identity")
	}
	return check.ExternalID, nil
}
