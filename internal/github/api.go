package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/httpx"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

const (
	defaultAPIURL = "https://api.github.com"
	// DefaultTokenKey is the key holding the GitHub token in github.auth.secretRef.
	DefaultTokenKey = "github_token"
	// defaultRunnerGroupID is the "Default" runner group every repository and
	// organization has.
	defaultRunnerGroupID = 1
)

// TokenFunc returns the GitHub token the broker authenticates with.
type TokenFunc func(ctx context.Context) (string, error)

// SecretReader is the subset of runtime.SecretReader used to load the token.
type SecretReader interface {
	ReadSecret(ctx context.Context, name string) (map[string]string, error)
}

// TokenFromSecret reads key from the Kubernetes secret name on every call, so
// rotated tokens are picked up without a restart.
func TokenFromSecret(reader SecretReader, name, key string) TokenFunc {
	if strings.TrimSpace(key) == "" {
		key = DefaultTokenKey
	}
	return func(ctx context.Context) (string, error) {
		if reader == nil || strings.TrimSpace(name) == "" {
			return "", errors.New("github.auth.secretRef is not configured")
		}
		data, err := reader.ReadSecret(ctx, name)
		if err != nil {
			return "", fmt.Errorf("read github token secret %s: %w", name, err)
		}
		token := strings.TrimSpace(data[key])
		if token == "" {
			return "", fmt.Errorf("github token secret %s has no %q", name, key)
		}
		return token, nil
	}
}

// Client is a minimal GitHub REST client for runner registration and run
// lookups. The token never leaves the broker.
type Client struct {
	baseURL string
	token   TokenSource
	http    *http.Client

	rateMu        sync.Mutex
	rateRemaining int
	rateReset     time.Time
	rateKnown     bool

	apiCalls atomic.Int64

	etagMu sync.Mutex
	etags  map[string]etagEntry
}

type etagEntry struct {
	etag string
	body []byte
}

// RateLimit reports the last X-RateLimit-Remaining/Reset seen on a response.
func (c *Client) RateLimit() (remaining int, reset time.Time, ok bool) {
	if c == nil {
		return 0, time.Time{}, false
	}
	c.rateMu.Lock()
	defer c.rateMu.Unlock()
	return c.rateRemaining, c.rateReset, c.rateKnown
}

func (c *Client) recordRateLimit(header http.Header) {
	raw := strings.TrimSpace(header.Get("X-RateLimit-Remaining"))
	if raw == "" {
		return
	}
	remaining, err := strconv.Atoi(raw)
	if err != nil {
		return
	}
	var reset time.Time
	if secs, err := strconv.ParseInt(strings.TrimSpace(header.Get("X-RateLimit-Reset")), 10, 64); err == nil && secs > 0 {
		reset = time.Unix(secs, 0).UTC()
	}
	c.rateMu.Lock()
	c.rateRemaining, c.rateReset, c.rateKnown = remaining, reset, true
	c.rateMu.Unlock()
}

func NewClient(token TokenFunc, httpClient *http.Client) *Client {
	var src TokenSource
	if token != nil {
		src = tokenFuncSource{fn: token}
	}
	return NewClientWithSource(src, httpClient)
}

// NewClientWithSource is NewClient for a TokenSource, including
// SecretTokenSource so a 401 can invalidate a cached installation token.
func NewClientWithSource(token TokenSource, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = httpx.New(httpx.Options{Timeout: 15 * time.Second})
	}
	return &Client{baseURL: defaultAPIURL, token: token, http: httpClient}
}

// WithBaseURL points the client at another API root (tests, GHES).
func (c *Client) WithBaseURL(base string) *Client {
	c.baseURL = strings.TrimRight(base, "/")
	return c
}

// JITConfig is a single-use runner registration returned by GitHub.
type JITConfig struct {
	RunnerID int64
	Encoded  string
}

// GenerateJITConfig registers an ephemeral runner on scope and returns its
// just-in-time configuration. The runner can run exactly one job and needs no
// further GitHub credentials.
func (c *Client) GenerateJITConfig(ctx context.Context, scope model.GitHubScope, runnerGroup, name string, labels []string) (JITConfig, error) {
	base, err := scopePath(scope)
	if err != nil {
		return JITConfig{}, err
	}
	groupID := int64(defaultRunnerGroupID)
	if strings.TrimSpace(runnerGroup) != "" && scope.Type == model.GitHubScopeOrganization {
		groupID, err = c.runnerGroupID(ctx, base, runnerGroup)
		if err != nil {
			return JITConfig{}, err
		}
	}
	body := map[string]any{
		"name":            name,
		"runner_group_id": groupID,
		"labels":          labels,
		"work_folder":     "_work",
	}
	var out struct {
		Runner struct {
			ID int64 `json:"id"`
		} `json:"runner"`
		EncodedJITConfig string `json:"encoded_jit_config"`
	}
	if err := c.do(ctx, http.MethodPost, base+"/actions/runners/generate-jitconfig", body, &out, http.StatusCreated); err != nil {
		return JITConfig{}, fmt.Errorf("generate jit config: %w", err)
	}
	if out.EncodedJITConfig == "" {
		return JITConfig{}, errors.New("generate jit config: empty encoded_jit_config")
	}
	return JITConfig{RunnerID: out.Runner.ID, Encoded: out.EncodedJITConfig}, nil
}

// DeleteRunner removes a runner registration. A runner that is already gone
// is not an error.
func (c *Client) DeleteRunner(ctx context.Context, scope model.GitHubScope, runnerID int64) error {
	base, err := scopePath(scope)
	if err != nil {
		return err
	}
	err = c.do(ctx, http.MethodDelete, fmt.Sprintf("%s/actions/runners/%d", base, runnerID), nil, nil, http.StatusNoContent)
	var status *StatusError
	if errors.As(err, &status) && status.Code == http.StatusNotFound {
		return nil
	}
	return err
}

// WorkflowRun is what the broker needs to know about who a run is for.
type WorkflowRun struct {
	ID         int64
	Path       string
	Event      string
	HeadBranch string
	HeadSHA    string
	RunAttempt int
	// HeadRepository is where the run's code comes from; for a pull request
	// from a fork it differs from the run's repository.
	HeadRepository string
	// Actor is the user whose event (push, pull request, ...) created the run.
	Actor string
	// TriggeringActor started this attempt; it differs from Actor on re-runs.
	TriggeringActor string
}

// WorkflowJob is the queued-job subset needed by the broker reconciler.
type WorkflowJob struct {
	CheckRunURL string    `json:"check_run_url"`
	Name        string    `json:"name"`
	HeadBranch  string    `json:"head_branch"`
	HeadSHA     string    `json:"head_sha"`
	RunAttempt  int       `json:"run_attempt"`
	ID          int64     `json:"id"`
	RunID       int64     `json:"run_id"`
	Status      string    `json:"status"`
	Labels      []string  `json:"labels"`
	CreatedAt   time.Time `json:"created_at"`
	StartedAt   time.Time `json:"started_at"`
}

// ListRepositories returns repositories visible to the configured owner or
// organization installation. Repository scopes return their single repo.
func (c *Client) ListRepositories(ctx context.Context, scope model.GitHubScope) ([]string, error) {
	if scope.Type == model.GitHubScopeRepository {
		repo, err := scope.ForRepository("")
		if err != nil {
			return nil, err
		}
		return []string{repo.Owner + "/" + repo.Repository}, nil
	}
	owner := strings.TrimSpace(scope.Owner)
	if scope.Type == model.GitHubScopeOrganization {
		owner = strings.TrimSpace(scope.Organization)
	}
	if owner == "" {
		return nil, errors.New("GitHub owner scope is empty")
	}
	// A GitHub App installation token sees its private repositories only
	// through /installation/repositories; /users/{owner}/repos lists public
	// repositories alone, which silently dropped private repos such as
	// a private home-lab repository from the queued-job reconcile (home#4157). Other
	// tokens (PATs) get 401/403/404 here and use the owner listing below.
	if repos, ok, err := c.listInstallationRepositories(ctx, owner); ok {
		return repos, err
	}
	path := "/orgs/" + url.PathEscape(owner) + "/repos"
	var repos []string
	for page := 1; page <= MaxRepositoryPages; page++ {
		var out []struct {
			FullName string `json:"full_name"`
			Archived bool   `json:"archived"`
		}
		query := "type=all"
		err := c.get(ctx, fmt.Sprintf("%s?%s&per_page=100&page=%d", path, query, page), &out)
		if page == 1 && scope.Type == model.GitHubScopeOwner {
			var status *StatusError
			if errors.As(err, &status) && status.Code == http.StatusNotFound {
				// Owner scope also supports a personal account. A user token
				// sees that account's private repositories only through
				// /user/repos; /users/{username}/repos lists public ones alone,
				// which silently dropped a private home-lab repository from the
				// queued-job reconcile.
				if own, ok := c.listAuthenticatedUserRepositories(ctx, owner); ok {
					return own, nil
				}
				path = "/users/" + url.PathEscape(owner) + "/repos"
				query = "type=owner"
				out = nil
				err = c.get(ctx, fmt.Sprintf("%s?%s&per_page=100&page=%d", path, query, page), &out)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("list repositories for %s: %w", owner, err)
		}
		for _, repo := range out {
			// Archived repositories cannot have queued workflow runs; listing
			// them would spend reconcile API calls for nothing.
			if repo.Archived {
				continue
			}
			if strings.TrimSpace(repo.FullName) != "" {
				repos = append(repos, repo.FullName)
			}
		}
		if len(out) < 100 {
			return repos, nil
		}
	}
	log.Printf("github: repository listing for %s stopped at the %d-page cap; later repositories were skipped", owner, MaxRepositoryPages)
	return repos, fmt.Errorf("list repositories for %s: %w (%d pages)", owner, ErrPageCapReached, MaxRepositoryPages)
}

// listAuthenticatedUserRepositories lists the non-archived repositories of
// the token's own user account when that account is owner. ok is false when
// the listing fails or the token belongs to another account, so the caller
// falls back to the public owner listing.
func (c *Client) listAuthenticatedUserRepositories(ctx context.Context, owner string) ([]string, bool) {
	var repos []string
	for page := 1; page <= MaxRepositoryPages; page++ {
		var out []struct {
			FullName string `json:"full_name"`
			Archived bool   `json:"archived"`
		}
		if err := c.get(ctx, fmt.Sprintf("/user/repos?affiliation=owner&visibility=all&per_page=100&page=%d", page), &out); err != nil {
			return nil, false
		}
		for _, repo := range out {
			name := strings.TrimSpace(repo.FullName)
			if repoOwner, _, found := strings.Cut(name, "/"); found && strings.EqualFold(repoOwner, owner) && !repo.Archived {
				repos = append(repos, name)
			}
		}
		if len(out) < 100 {
			break
		}
	}
	if len(repos) == 0 {
		return nil, false
	}
	return repos, true
}

// listInstallationRepositories lists the repositories of the token's GitHub
// App installation that belong to owner. ok is false when the token is not an
// installation token, so the caller falls back to the owner listing.
func (c *Client) listInstallationRepositories(ctx context.Context, owner string) (repos []string, ok bool, err error) {
	for page := 1; page <= MaxRepositoryPages; page++ {
		var out struct {
			Repositories []struct {
				FullName string `json:"full_name"`
				Archived bool   `json:"archived"`
			} `json:"repositories"`
		}
		err := c.get(ctx, fmt.Sprintf("/installation/repositories?per_page=100&page=%d", page), &out)
		if err != nil {
			var status *StatusError
			if page == 1 && errors.As(err, &status) && (status.Code == http.StatusUnauthorized || status.Code == http.StatusForbidden || status.Code == http.StatusNotFound) {
				return nil, false, nil
			}
			return nil, true, fmt.Errorf("list installation repositories for %s: %w", owner, err)
		}
		for _, repo := range out.Repositories {
			if repo.Archived {
				// Archived repositories cannot have queued workflow runs.
				continue
			}
			name := strings.TrimSpace(repo.FullName)
			if repoOwner, _, found := strings.Cut(name, "/"); found && strings.EqualFold(repoOwner, owner) {
				repos = append(repos, name)
			}
		}
		if len(out.Repositories) < 100 {
			return repos, true, nil
		}
	}
	log.Printf("github: installation repository listing for %s stopped at the %d-page cap; later repositories were skipped", owner, MaxRepositoryPages)
	return repos, true, fmt.Errorf("list installation repositories for %s: %w (%d pages)", owner, ErrPageCapReached, MaxRepositoryPages)
}

// MaxQueuedRunPages caps the queued-run pages read per repository per
// reconcile pass so a deep backlog cannot exhaust the API budget.
const MaxQueuedRunPages = 10

// MaxRepositoryPages caps the repository pages read for one owner (10k repos).
const MaxRepositoryPages = 100

// MaxRunnerPages caps the self-hosted runner pages read for one scope (5k runners).
const MaxRunnerPages = 50

// MaxWorkflowJobPages caps the job pages read for one workflow run.
const MaxWorkflowJobPages = 10

// ErrPageCapReached is wrapped by list calls that stopped at their page cap.
// The results returned alongside it are valid but incomplete.
var ErrPageCapReached = errors.New("page cap reached; results truncated")

// APICalls reports how many GitHub API requests this client has issued.
func (c *Client) APICalls() int64 {
	if c == nil {
		return 0
	}
	return c.apiCalls.Load()
}

// ListQueuedWorkflowRuns returns ids of queued workflow runs in one repository
// created at or after since (zero means no bound). In-progress runs are not
// scanned: their queued jobs are rare and scanning them dominates API usage.
func (c *Client) ListQueuedWorkflowRuns(ctx context.Context, repository string, since time.Time) ([]int64, error) {
	base, err := repositoryPath(repository)
	if err != nil {
		return nil, err
	}
	type listedRun struct {
		ID      int64     `json:"id"`
		Created time.Time `json:"created_at"`
	}
	var listed []listedRun
	truncated := false
	seen := map[int64]struct{}{}
	created := ""
	if !since.IsZero() {
		created = "&created=" + url.QueryEscape(">="+since.UTC().Format(time.RFC3339))
	}
	for _, status := range []string{"queued"} {
		for page := 1; page <= MaxQueuedRunPages; page++ {
			var out struct {
				WorkflowRuns []listedRun `json:"workflow_runs"`
			}
			path := fmt.Sprintf("%s/actions/runs?status=%s%s&per_page=100&page=%d", base, status, created, page)
			if err := c.do(ctx, http.MethodGet, path, nil, &out, http.StatusOK); err != nil {
				return nil, fmt.Errorf("list %s workflow runs for %s: %w", status, repository, err)
			}
			for _, run := range out.WorkflowRuns {
				if run.ID <= 0 {
					continue
				}
				if _, ok := seen[run.ID]; ok {
					continue
				}
				seen[run.ID] = struct{}{}
				listed = append(listed, run)
			}
			if len(out.WorkflowRuns) < 100 {
				break
			}
			if page == MaxQueuedRunPages {
				truncated = true
			}
		}
	}
	// GitHub lists newest first. Reconcile stops at its API-call budget, so
	// walk oldest first: a fresh run must not hide an older queued job
	// (home#4633). Runs with no created_at keep API order. The page cap can
	// still omit runs older than the fetched pages.
	sort.SliceStable(listed, func(i, j int) bool {
		ai, aj := listed[i].Created, listed[j].Created
		if ai.IsZero() || aj.IsZero() || ai.Equal(aj) {
			return false
		}
		return ai.Before(aj)
	})
	ids := make([]int64, 0, len(listed))
	for _, run := range listed {
		ids = append(ids, run.ID)
	}
	if truncated {
		return ids, fmt.Errorf("list queued workflow runs for %s: %w (%d pages)", repository, ErrPageCapReached, MaxQueuedRunPages)
	}
	return ids, nil
}

// ListWorkflowJobs returns the jobs for one workflow run, following at most
// MaxWorkflowJobPages pages; a longer run returns the jobs read so far with an
// error wrapping ErrPageCapReached.
func (c *Client) ListWorkflowJobs(ctx context.Context, repository string, runID int64) ([]WorkflowJob, error) {
	base, err := repositoryPath(repository)
	if err != nil {
		return nil, err
	}
	if runID <= 0 {
		return nil, errors.New("workflow run id must be positive")
	}
	var jobs []WorkflowJob
	for page := 1; page <= MaxWorkflowJobPages; page++ {
		var out struct {
			Jobs []WorkflowJob `json:"jobs"`
		}
		path := fmt.Sprintf("%s/actions/runs/%d/jobs?per_page=100&page=%d", base, runID, page)
		if err := c.do(ctx, http.MethodGet, path, nil, &out, http.StatusOK); err != nil {
			return nil, fmt.Errorf("list workflow jobs for %s run %d: %w", repository, runID, err)
		}
		for i := range out.Jobs {
			if out.Jobs[i].RunID == 0 {
				out.Jobs[i].RunID = runID
			}
		}
		jobs = append(jobs, out.Jobs...)
		if len(out.Jobs) < 100 {
			return jobs, nil
		}
	}
	return jobs, fmt.Errorf("list workflow jobs for %s run %d: %w (%d pages)", repository, runID, ErrPageCapReached, MaxWorkflowJobPages)
}

func repositoryPath(repository string) (string, error) {
	owner, repo, ok := strings.Cut(strings.TrimSpace(repository), "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return "", fmt.Errorf("invalid repository %q", repository)
	}
	return fmt.Sprintf("/repos/%s/%s", url.PathEscape(owner), url.PathEscape(repo)), nil
}

// GetWorkflowJob reads one workflow job by id. Used by the queued-job rescue
// pass to re-serve jobs whose prior allocation ended while GitHub still shows
// them as queued (uecb#201).
func (c *Client) GetWorkflowJob(ctx context.Context, repository string, jobID int64) (WorkflowJob, error) {
	base, err := repositoryPath(repository)
	if err != nil {
		return WorkflowJob{}, err
	}
	if jobID <= 0 {
		return WorkflowJob{}, errors.New("workflow job id must be positive")
	}
	var out WorkflowJob
	path := fmt.Sprintf("%s/actions/jobs/%d", base, jobID)
	if err := c.do(ctx, http.MethodGet, path, nil, &out, http.StatusOK); err != nil {
		return WorkflowJob{}, fmt.Errorf("get workflow job %s#%d: %w", repository, jobID, err)
	}
	return out, nil
}

// GetWorkflowRun reads the run that a workflow job belongs to.
func (c *Client) GetWorkflowRun(ctx context.Context, repository string, runID int64) (WorkflowRun, error) {
	owner, repo, ok := strings.Cut(strings.TrimSpace(repository), "/")
	if !ok || owner == "" || repo == "" || runID <= 0 {
		return WorkflowRun{}, fmt.Errorf("invalid workflow run %s#%d", repository, runID)
	}
	type login struct {
		Login string `json:"login"`
	}
	var out struct {
		ID             int64  `json:"id"`
		Path           string `json:"path"`
		Event          string `json:"event"`
		HeadBranch     string `json:"head_branch"`
		HeadSHA        string `json:"head_sha"`
		RunAttempt     int    `json:"run_attempt"`
		HeadRepository *struct {
			FullName string `json:"full_name"`
		} `json:"head_repository"`
		Actor           *login `json:"actor"`
		TriggeringActor *login `json:"triggering_actor"`
	}
	path := fmt.Sprintf("/repos/%s/%s/actions/runs/%d", url.PathEscape(owner), url.PathEscape(repo), runID)
	if err := c.do(ctx, http.MethodGet, path, nil, &out, http.StatusOK); err != nil {
		return WorkflowRun{}, fmt.Errorf("get workflow run: %w", err)
	}
	if out.HeadRepository == nil || strings.TrimSpace(out.HeadRepository.FullName) == "" {
		return WorkflowRun{}, errors.New("get workflow run: no head_repository")
	}
	run := WorkflowRun{
		ID: out.ID, Path: out.Path, Event: out.Event, HeadBranch: out.HeadBranch,
		HeadSHA: out.HeadSHA, RunAttempt: out.RunAttempt, HeadRepository: out.HeadRepository.FullName,
	}
	if out.Actor != nil {
		run.Actor = out.Actor.Login
	}
	if out.TriggeringActor != nil {
		run.TriggeringActor = out.TriggeringActor.Login
	}
	return run, nil
}

// WorkflowBranch is the current branch identity returned by GitHub.
type WorkflowBranch struct {
	Name      string `json:"name"`
	Protected bool   `json:"protected"`
	Commit    struct {
		SHA string `json:"sha"`
	} `json:"commit"`
}

// GetWorkflowBranch reads trusted branch metadata independently of the event.
func (c *Client) GetWorkflowBranch(ctx context.Context, repository, branch string) (WorkflowBranch, error) {
	base, err := repositoryPath(repository)
	if err != nil {
		return WorkflowBranch{}, err
	}
	if strings.TrimSpace(branch) == "" {
		return WorkflowBranch{}, errors.New("workflow branch is required")
	}
	var out WorkflowBranch
	if err := c.do(ctx, http.MethodGet, base+"/branches/"+url.PathEscape(branch), nil, &out, http.StatusOK); err != nil {
		return WorkflowBranch{}, fmt.Errorf("get workflow branch: %w", err)
	}
	return out, nil
}

// WorkflowRunHeadRepository returns the repository a workflow run's code
// comes from.
func (c *Client) WorkflowRunHeadRepository(ctx context.Context, repository string, runID int64) (string, error) {
	run, err := c.GetWorkflowRun(ctx, repository, runID)
	return run.HeadRepository, err
}

func (c *Client) runnerGroupID(ctx context.Context, base, name string) (int64, error) {
	var out struct {
		RunnerGroups []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"runner_groups"`
	}
	if err := c.do(ctx, http.MethodGet, base+"/actions/runner-groups?per_page=100", nil, &out, http.StatusOK); err != nil {
		return 0, fmt.Errorf("list runner groups: %w", err)
	}
	for _, group := range out.RunnerGroups {
		if strings.EqualFold(group.Name, name) {
			return group.ID, nil
		}
	}
	return 0, fmt.Errorf("runner group %q not found", name)
}

// StatusError is a non-success GitHub API response.
type StatusError struct {
	Code    int
	Message string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("github api status %d: %s", e.Code, e.Message)
}

func (c *Client) do(ctx context.Context, method, path string, body, out any, want int) error {
	_, _, data, err := c.doBytes(ctx, method, path, nil, body, want)
	if err != nil {
		return err
	}
	return decodeGitHubJSON(data, out)
}

// get is do() for GET requests that reuse an ETag. A 304 returns the cached
// body; GitHub does not count that 304 against the primary rate limit.
func (c *Client) get(ctx context.Context, path string, out any) error {
	extra := http.Header{}
	c.etagMu.Lock()
	cached, ok := c.etags[path]
	if ok && cached.etag != "" {
		extra.Set("If-None-Match", cached.etag)
	}
	c.etagMu.Unlock()
	status, hdr, data, err := c.doBytes(ctx, http.MethodGet, path, extra, nil, http.StatusOK, http.StatusNotModified)
	if err != nil {
		return err
	}
	if status == http.StatusNotModified {
		if !ok {
			return fmt.Errorf("github: 304 for %s without a cached body", path)
		}
		data = cached.body
	} else if etag := strings.TrimSpace(hdr.Get("ETag")); etag != "" {
		c.etagMu.Lock()
		if c.etags == nil {
			c.etags = map[string]etagEntry{}
		}
		c.etags[path] = etagEntry{etag: etag, body: append([]byte(nil), data...)}
		c.etagMu.Unlock()
	}
	return decodeGitHubJSON(data, out)
}

func decodeGitHubJSON(data []byte, out any) error {
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode github response: %w", err)
		}
	}
	return nil
}

func (c *Client) doBytes(ctx context.Context, method, path string, extra http.Header, body any, want ...int) (int, http.Header, []byte, error) {
	var status int
	var hdr http.Header
	var data []byte
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		status, hdr, data, err = c.doBytesOnce(ctx, method, path, extra, body, want...)
		var apiErr *StatusError
		if attempt == 0 && errors.As(err, &apiErr) && apiErr.Code == http.StatusUnauthorized {
			if inv, ok := c.token.(interface{ Invalidate() }); ok {
				inv.Invalidate()
			}
			continue
		}
		return status, hdr, data, err
	}
	return status, hdr, data, err
}

// ErrJITRegistrationDeferred means no JIT HTTP request was sent because
// the polling caller's minimum time was already exhausted.
var ErrJITRegistrationDeferred = errors.New("insufficient reconcile deadline for JIT registration")

type jitMinimumTimeKey struct{}

// WithJITMinimumTime reserves a useful registration window for polling
// callers. Normal webhook/API allocations do not set this floor.
func WithJITMinimumTime(ctx context.Context, floor time.Duration) context.Context {
	return context.WithValue(ctx, jitMinimumTimeKey{}, floor)
}

func (c *Client) doBytesOnce(ctx context.Context, method, path string, extra http.Header, body any, want ...int) (int, http.Header, []byte, error) {
	if c == nil || c.token == nil {
		return 0, nil, nil, errors.New("github client is not configured")
	}
	token, err := c.token.Token(ctx)
	if err != nil {
		return 0, nil, nil, err
	}
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, nil, nil, err
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, values := range extra {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	if method == http.MethodPost && strings.HasSuffix(path, "/actions/runners/generate-jitconfig") {
		if floor, marked := ctx.Value(jitMinimumTimeKey{}).(time.Duration); marked {
			if deadline, limited := ctx.Deadline(); limited && time.Until(deadline) < floor {
				return 0, nil, nil, ErrJITRegistrationDeferred
			}
		}
	}
	c.apiCalls.Add(1)
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	c.recordRateLimit(resp.Header)
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	allowed := false
	for _, code := range want {
		if resp.StatusCode == code {
			allowed = true
			break
		}
	}
	if !allowed {
		var msg struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &msg)
		if msg.Message == "" {
			msg.Message = strings.TrimSpace(string(data))
		}
		return resp.StatusCode, resp.Header.Clone(), data, &StatusError{Code: resp.StatusCode, Message: msg.Message}
	}
	return resp.StatusCode, resp.Header.Clone(), data, nil
}

func scopePath(scope model.GitHubScope) (string, error) {
	switch strings.TrimSpace(scope.Type) {
	case model.GitHubScopeOrganization:
		return "/orgs/" + url.PathEscape(strings.TrimSpace(scope.Organization)), nil
	case model.GitHubScopeRepository:
		return fmt.Sprintf("/repos/%s/%s", url.PathEscape(strings.TrimSpace(scope.Owner)), url.PathEscape(strings.TrimSpace(scope.Repository))), nil
	default:
		return "", fmt.Errorf("github scope %q must be resolved to an organization or repository first", scope.Type)
	}
}

// Runner is the public identity and scheduling state of a registered worker.
type Runner struct {
	ID     int64         `json:"id"`
	Name   string        `json:"name"`
	Status string        `json:"status"`
	Busy   bool          `json:"busy"`
	Labels []RunnerLabel `json:"labels"`
}
type RunnerLabel struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

func (c *Client) ListRunners(ctx context.Context, scope model.GitHubScope) ([]Runner, error) {
	base, err := scopePath(scope)
	if err != nil {
		return nil, err
	}
	var result []Runner
	for page := 1; page <= MaxRunnerPages; page++ {
		var out struct {
			Runners []Runner `json:"runners"`
		}
		if err := c.do(ctx, http.MethodGet, fmt.Sprintf("%s/actions/runners?per_page=100&page=%d", base, page), nil, &out, http.StatusOK); err != nil {
			return nil, err
		}
		result = append(result, out.Runners...)
		if len(out.Runners) < 100 {
			return result, nil
		}
	}
	log.Printf("github: runner listing for %s stopped at the %d-page cap; later runners were skipped", base, MaxRunnerPages)
	return result, fmt.Errorf("list runners for %s: %w (%d pages)", base, ErrPageCapReached, MaxRunnerPages)
}
func (c *Client) AddRunnerLabels(ctx context.Context, scope model.GitHubScope, id int64, labels []string) error {
	base, err := scopePath(scope)
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, fmt.Sprintf("%s/actions/runners/%d/labels", base, id), map[string]any{"labels": labels}, nil, http.StatusOK)
}
func (c *Client) RemoveRunnerLabel(ctx context.Context, scope model.GitHubScope, id int64, label string) error {
	base, err := scopePath(scope)
	if err != nil {
		return err
	}
	err = c.do(ctx, http.MethodDelete, fmt.Sprintf("%s/actions/runners/%d/labels/%s", base, id, url.PathEscape(label)), nil, nil, http.StatusOK)
	var status *StatusError
	if errors.As(err, &status) && status.Code == http.StatusNotFound {
		return nil
	}
	return err
}
