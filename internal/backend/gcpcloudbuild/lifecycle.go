package gcpcloudbuild

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const providerOrigin = "https://cloudbuild.googleapis.com"

var (
	projectID      = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	regionID       = regexp.MustCompile(`^(global|[a-z][a-z0-9-]{2,30}[a-z0-9])$`)
	objectID       = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	immutableImage = regexp.MustCompile(`^[a-z0-9.-]+(/[a-z0-9._-]+)+@sha256:[0-9a-f]{64}$`)
	shieldedToken  = regexp.MustCompile(`^[A-Za-z0-9_.~+/-]+=*$`)
	errUncertain   = errors.New("Cloud Build state unknown; keep the reservation and do not resubmit")
)

type tokenSource interface {
	Token(context.Context) (string, error)
}

type lifecycle struct {
	project, location, image, serviceAccount, workerSubject string
	tokens                                                  tokenSource
	client                                                  *http.Client
}

func newLifecycle(project, location, image, serviceAccount, workerSubject string, tokens tokenSource, t http.RoundTripper) (*lifecycle, error) {
	// Exact dedicated project service account; no fallback to the default identity.
	suffix := "@" + project + ".iam.gserviceaccount.com"
	local := strings.TrimSuffix(serviceAccount, suffix)
	if !projectID.MatchString(project) || !regionID.MatchString(location) || !immutableImage.MatchString(image) ||
		!strings.HasSuffix(serviceAccount, suffix) || !projectID.MatchString(local) || !numericSubject.MatchString(workerSubject) || tokens == nil {
		return nil, ErrUnverified
	}
	if t == nil {
		t = http.DefaultTransport
	}
	return &lifecycle{project, location, image, serviceAccount, workerSubject, tokens, &http.Client{
		Transport: t, Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

type buildRef struct {
	Name           string   `json:"name"`
	ID             string   `json:"id"`
	Project        string   `json:"projectId"`
	ServiceAccount string   `json:"serviceAccount"`
	Status         string   `json:"status"`
	Tags           []string `json:"tags"`
}

func (r buildRef) terminal() bool {
	switch r.Status {
	case "SUCCESS", "FAILURE", "INTERNAL_ERROR", "TIMEOUT", "CANCELLED", "EXPIRED":
		return true
	}
	return false
}

func (c *lifecycle) base() string {
	return "/v1/projects/" + c.project + "/locations/" + c.location + "/builds"
}

// Address the service account by immutable IAM ID; the email can be reused
// after deletion, and is used only as an additional signed identity check.
func (c *lifecycle) serviceAccountResource() string {
	return "projects/" + c.project + "/serviceAccounts/" + c.workerSubject
}

func attemptTag(attempt string) string { return "uecb-" + attempt }

func (c *lifecycle) exact(r buildRef, attempt string) bool {
	if !objectID.MatchString(r.ID) || r.Name != strings.TrimPrefix(c.base(), "/v1/")+"/"+r.ID ||
		(r.Project != "" && r.Project != c.project) || !objectID.MatchString(attempt) {
		return false
	}
	if r.Status != "QUEUED" && r.Status != "PENDING" && r.Status != "WORKING" && !r.terminal() {
		return false
	}
	return len(r.Tags) == 1 && r.Tags[0] == attemptTag(attempt)
}

func sendOnce(ctx context.Context, c *lifecycle, method, path string, body any, out any) error {
	return sendBefore(ctx, c, method, path, body, out, nil)
}

func sendBefore(ctx context.Context, c *lifecycle, method, path string, body any, out any, check func() error) error {
	var read io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return errUncertain
		}
		// An opaque Reader prevents transport-level replay using GetBody.
		read = struct{ io.Reader }{bytes.NewReader(raw)}
	}
	req, err := http.NewRequestWithContext(ctx, method, providerOrigin+path, read)
	if err != nil {
		return errUncertain
	}
	token, err := c.tokens.Token(ctx)
	if err != nil || len(token) > 8192 || !shieldedToken.MatchString(token) {
		return errUncertain
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if ctx.Err() != nil || (check != nil && check() != nil) {
		return errUncertain
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return errUncertain
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%w (HTTP %d)", errUncertain, resp.StatusCode)
	}
	limited := io.LimitReader(resp.Body, (1<<20)+1)
	raw, err := io.ReadAll(limited)
	if err != nil || len(raw) > 1<<20 || json.Unmarshal(raw, out) != nil {
		return errUncertain
	}
	return nil
}

func seconds(d time.Duration) string { return strconv.FormatInt(int64(d/time.Second), 10) + "s" }

// claimCreate is a future durable transactional operation: reserve the exact
// hold against the payer and mark this immutable attempt dispatched BEFORE
// returning an absolute cutoff. Replays must never receive a second deadline.
type claimCreate func(context.Context, string, Hold, [32]byte) (time.Time, error)

// submit creates at most one operation. A missing or malformed acknowledgement
// remains ambiguous; only lookup, not a second create, is permitted.
func (c *lifecycle) submit(ctx context.Context, attempt string, shape Shape, proof AccountProof, clock func() time.Time, claim claimCreate) (buildRef, error) {
	if !objectID.MatchString(attempt) || claim == nil || clock == nil ||
		shape.ExecutionTimeout%time.Second != 0 || shape.QueueTTL%time.Second != 0 {
		return buildRef{}, ErrUnverified
	}
	now := clock()
	hold, err := PlanHold(shape, proof, now)
	if err != nil {
		return buildRef{}, err
	}
	// No caller-supplied source, commands, overrides, volume, env, outputs,
	// key material or paid pool. The fixed image entrypoint is the pilot job.
	body := map[string]any{
		"steps":          []map[string]string{{"name": c.image}},
		"serviceAccount": c.serviceAccountResource(),
		"tags":           []string{attemptTag(attempt)},
		"timeout":        seconds(shape.ExecutionTimeout), "queueTtl": seconds(shape.QueueTTL),
		"options": map[string]any{"machineType": "E2_STANDARD_2", "logging": "NONE", "diskSizeGb": strconv.Itoa(shape.DiskGiB)},
	}
	bytes, err := json.Marshal(body)
	if err != nil {
		return buildRef{}, ErrUnverified
	}
	requestDigest := c.requestDigest(bytes)
	storeCutoff, err := claim(ctx, attempt, hold, requestDigest)
	if err != nil || storeCutoff.IsZero() {
		return buildRef{}, errUncertain
	}
	// An ambiguous dispatch or a late hold is never released here.
	fresh := clock()
	if fresh.Before(now) {
		return buildRef{}, errUncertain
	}
	cutoff := proof.CheckedAt.Add(maxProofAge)
	horizon := proof.WindowEndsAt.Add(-shape.QueueTTL - shape.ExecutionTimeout - shape.BilledPadding)
	if horizon.Before(cutoff) {
		cutoff = horizon
	}
	if storeCutoff.Before(cutoff) {
		cutoff = storeCutoff
	}
	if !fresh.Before(cutoff) {
		return buildRef{}, errUncertain
	}
	ctx, cancel := context.WithTimeout(ctx, cutoff.Sub(fresh))
	defer cancel()

	var op struct {
		Metadata struct {
			Build buildRef `json:"build"`
		} `json:"metadata"`
	}
	if err := sendBefore(ctx, c, http.MethodPost, c.base(), body, &op, func() error {
		current := clock()
		if current.Before(fresh) || !current.Before(cutoff) {
			return errUncertain
		}
		return nil
	}); err != nil {
		return buildRef{}, err
	}
	if !c.exact(op.Metadata.Build, attempt) {
		return buildRef{}, errUncertain
	}
	return op.Metadata.Build, nil
}

// find performs a bounded, read-only project/location lookup. No match,
// truncation, duplicate identity, or API error leaves the outcome unknown.
func (c *lifecycle) find(ctx context.Context, attempt string) (buildRef, error) {
	if !objectID.MatchString(attempt) {
		return buildRef{}, ErrUnverified
	}
	token := ""
	var found buildRef
	for page := 0; page < 3; page++ {
		query := url.Values{"pageSize": {"50"}}
		if token != "" {
			query.Set("pageToken", token)
		}
		var result struct {
			Builds []buildRef `json:"builds"`
			Next   string     `json:"nextPageToken"`
		}
		if err := sendOnce(ctx, c, http.MethodGet, c.base()+"?"+query.Encode(), nil, &result); err != nil {
			return buildRef{}, err
		}
		for _, r := range result.Builds {
			var tagged bool
			for _, tag := range r.Tags {
				if tag == attemptTag(attempt) {
					tagged = true
					break
				}
			}
			if !tagged {
				continue
			}
			if !c.exact(r, attempt) || found.ID != "" {
				return buildRef{}, errUncertain
			}
			found = r
		}
		if result.Next == "" && found.ID != "" {
			return found, nil
		}
		if result.Next == "" || len(result.Next) > 2048 || result.Next == token {
			break
		}
		token = result.Next
	}
	return buildRef{}, errUncertain
}

func (c *lifecycle) status(ctx context.Context, id, attempt string) (buildRef, error) {
	if !objectID.MatchString(id) || !objectID.MatchString(attempt) {
		return buildRef{}, ErrUnverified
	}
	var b buildRef
	if err := sendOnce(ctx, c, http.MethodGet, c.base()+"/"+id, nil, &b); err != nil {
		return buildRef{}, err
	}
	if b.ID != id || !c.exact(b, attempt) {
		return buildRef{}, errUncertain
	}
	return b, nil
}

func (c *lifecycle) cancel(ctx context.Context, id, attempt string) (buildRef, error) {
	b, err := c.status(ctx, id, attempt)
	if err != nil || b.terminal() {
		return b, err
	}
	var result buildRef
	if err := sendOnce(ctx, c, http.MethodPost, c.base()+"/"+id+":cancel", struct{}{}, &result); err != nil {
		return buildRef{}, err
	}
	if result.ID != id || !c.exact(result, attempt) {
		return buildRef{}, errUncertain
	}
	// Cancellation acknowledgement is not a terminal billing receipt.
	return result, nil
}
