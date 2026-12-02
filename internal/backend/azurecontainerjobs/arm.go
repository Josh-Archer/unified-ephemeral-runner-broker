package azurecontainerjobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	armOrigin   = "https://management.azure.com"
	loginOrigin = "https://login.microsoftonline.com"
	apiVersion  = "2025-07-01"
	maxBody     = 2 << 20
)

var (
	uuid        = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	group       = regexp.MustCompile(`^[a-zA-Z0-9_().-]{1,90}$`)
	job         = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}[a-z0-9]$`)
	runnerImage = regexp.MustCompile(`^ghcr[.]io/josh-archer/uecb-azure-container-apps-job@sha256:[0-9a-f]{64}$`)
)

type settings struct {
	tenantID, clientID, subscriptionID, resourceGroup, jobName, tokenFile, image string
	trustedRepositories                                                          map[string]struct{}
}

func parseSettings(data map[string]string) (settings, error) {
	get := func(k string) string { return strings.TrimSpace(data[k]) }
	s := settings{
		tenantID: get("tenant_id"), clientID: get("client_id"), subscriptionID: get("subscription_id"),
		resourceGroup: get("resource_group"), jobName: get("job_name"), tokenFile: get("federated_token_file"), image: get("runner_image"),
		trustedRepositories: map[string]struct{}{},
	}
	if !uuid.MatchString(s.tenantID) || !uuid.MatchString(s.clientID) || !uuid.MatchString(s.subscriptionID) ||
		!group.MatchString(s.resourceGroup) || s.resourceGroup == "." || s.resourceGroup == ".." || !job.MatchString(s.jobName) || !runnerImage.MatchString(s.image) {
		return settings{}, errors.New("invalid Azure Container Apps Jobs resource or pinned image settings")
	}
	if !strings.HasPrefix(s.tokenFile, "/var/run/secrets/azure/tokens/") || filepath.Clean(s.tokenFile) != s.tokenFile ||
		filepath.Dir(s.tokenFile) != "/var/run/secrets/azure/tokens" {
		return settings{}, errors.New("Azure Container Apps Jobs requires a projected Azure workload identity token path")
	}
	for _, repo := range strings.Split(get("trusted_repositories"), ",") {
		repo = strings.ToLower(strings.TrimSpace(repo))
		if !repositoryName.MatchString(repo) {
			return settings{}, errors.New("Azure Container Apps Jobs requires exact trusted repositories")
		}
		s.trustedRepositories[repo] = struct{}{}
	}
	return s, nil
}

func (s settings) path() string {
	return "/subscriptions/" + s.subscriptionID + "/resourceGroups/" + s.resourceGroup + "/providers/Microsoft.App/jobs/" + s.jobName
}

type armClient struct {
	http     *http.Client
	readFile func(string) ([]byte, error)
	mu       sync.Mutex
	tokens   map[string]accessToken
}

type accessToken struct {
	value   string
	expires time.Time
}

func newARMClient() *armClient {
	return &armClient{
		http:     &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		readFile: os.ReadFile,
		tokens:   map[string]accessToken{},
	}
}

func (a *armClient) token(ctx context.Context, s settings) (string, error) {
	key := s.tenantID + "/" + s.clientID + "/" + s.tokenFile
	a.mu.Lock()
	token := a.tokens[key]
	a.mu.Unlock()
	if token.expires.After(time.Now().Add(30 * time.Second)) {
		return token.value, nil
	}
	jwt, err := a.readFile(s.tokenFile)
	if err != nil || len(jwt) > 32<<10 || strings.TrimSpace(string(jwt)) == "" {
		return "", errors.New("cannot read projected Azure workload identity token")
	}
	values := url.Values{
		"client_id": {s.clientID}, "scope": {"https://management.azure.com/.default"},
		"grant_type": {"client_credentials"}, "client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
		"client_assertion": {strings.TrimSpace(string(jwt))},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, loginOrigin+"/"+s.tenantID+"/oauth2/v2.0/token", strings.NewReader(values.Encode()))
	if err != nil {
		return "", errors.New("cannot build Azure token request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.http.Do(req)
	if err != nil {
		return "", errors.New("Azure workload identity token exchange unavailable")
	}
	defer resp.Body.Close()
	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&parsed) != nil ||
		parsed.AccessToken == "" || parsed.ExpiresIn < 1 {
		return "", errors.New("Azure workload identity token exchange rejected")
	}
	a.mu.Lock()
	a.tokens[key] = accessToken{parsed.AccessToken, time.Now().Add(time.Duration(min(300, parsed.ExpiresIn)) * time.Second)}
	a.mu.Unlock()
	return parsed.AccessToken, nil
}

type armReply struct {
	code     int
	body     []byte
	location string
}

func (a *armClient) call(ctx context.Context, s settings, method, path string, body []byte) (armReply, error) {
	// Callers pass only locally assembled resource paths or validated ARM LRO
	// paths. Never forward Azure or GitHub credentials across hosts/redirects.
	token, err := a.token(ctx, s)
	if err != nil {
		return armReply{}, err
	}
	req, err := http.NewRequestWithContext(ctx, method, armOrigin+path, bytes.NewReader(body))
	if err != nil {
		return armReply{}, errors.New("cannot build Azure Container Apps Jobs request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return armReply{}, errors.New("Azure Container Apps Jobs request unavailable")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return armReply{}, errors.New("Azure Container Apps Jobs returned an unreadable response")
	}
	return armReply{code: resp.StatusCode, body: raw, location: resp.Header.Get("Location")}, nil
}

func api(path string) string { return path + "?api-version=" + apiVersion }

type jobResource struct {
	ID       string
	Identity struct {
		Type                   string
		UserAssignedIdentities map[string]any
	}
	Properties struct {
		ProvisioningState, WorkloadProfileName string
		Configuration                          struct {
			TriggerType                               string
			ReplicaTimeout, ReplicaRetryLimit         *int
			ManualTriggerConfig                       struct{ Parallelism, ReplicaCompletionCount int }
			ScheduleTriggerConfig, EventTriggerConfig any
			Secrets, Registries, IdentitySettings     []any
		}
		Template struct {
			InitContainers, Volumes []any
			Containers              []struct {
				Name, Image                      string
				Command, Args, Env, VolumeMounts []any
				Resources                        struct {
					CPU    float64
					Memory string
				}
			}
		}
	}
}

func (a *armClient) verifyJob(ctx context.Context, s settings) error {
	r, err := a.call(ctx, s, http.MethodGet, api(s.path()), nil)
	if err != nil {
		return err
	}
	if r.code != http.StatusOK {
		return fmt.Errorf("Azure Container Apps Jobs readback failed (HTTP %d)", r.code)
	}
	var j jobResource
	if json.Unmarshal(r.body, &j) != nil || !strings.EqualFold(j.ID, s.path()) {
		return errors.New("Azure Container Apps Jobs resource identity mismatch")
	}
	p := j.Properties
	c, t := p.Configuration, p.Template
	if p.ProvisioningState != "Succeeded" || (j.Identity.Type != "" && j.Identity.Type != "None") || len(j.Identity.UserAssignedIdentities) != 0 ||
		p.WorkloadProfileName != "Consumption" || c.TriggerType != "Manual" ||
		c.ReplicaTimeout == nil || *c.ReplicaTimeout != int(jobTimeout/time.Second) || c.ReplicaRetryLimit == nil || *c.ReplicaRetryLimit != 0 ||
		c.ManualTriggerConfig.Parallelism != 1 || c.ManualTriggerConfig.ReplicaCompletionCount != 1 ||
		c.ScheduleTriggerConfig != nil || c.EventTriggerConfig != nil || len(c.Secrets)+len(c.Registries)+len(c.IdentitySettings) != 0 ||
		len(t.InitContainers)+len(t.Volumes) != 0 || len(t.Containers) != 1 {
		return errors.New("Azure Container Apps Jobs resource is not the approved idle, single-slot, secretless Consumption Job")
	}
	runner := t.Containers[0]
	if runner.Name != "runner" || runner.Image != s.image || runner.Resources.CPU != 1 || runner.Resources.Memory != "2Gi" ||
		len(runner.Command)+len(runner.Args)+len(runner.Env)+len(runner.VolumeMounts) != 0 {
		return errors.New("Azure Container Apps Jobs runner image or template has drifted")
	}
	return nil
}

type jobExecution struct {
	ID, Name   string
	Properties struct{ Status string }
}

func validExecution(s settings, id string) bool {
	prefix := s.path() + "/executions/"
	if len(id) <= len(prefix) || !strings.EqualFold(id[:len(prefix)], prefix) {
		return false
	}
	name := id[len(prefix):]
	return executionName.MatchString(name) && strings.HasPrefix(strings.ToLower(name), strings.ToLower(s.jobName)+"-")
}

func terminal(status string) bool {
	switch strings.ToLower(status) {
	case "succeeded", "failed", "stopped", "canceled", "cancelled":
		return true
	default:
		return false
	}
}

func (a *armClient) busy(ctx context.Context, s settings) (bool, error) {
	r, err := a.call(ctx, s, http.MethodGet, api(s.path()+"/executions"), nil)
	if err != nil {
		return false, err
	}
	if r.code != http.StatusOK {
		return false, fmt.Errorf("Azure Container Apps Jobs inventory failed (HTTP %d)", r.code)
	}
	var list struct {
		Value    []jobExecution
		NextLink string
	}
	if json.Unmarshal(r.body, &list) != nil || list.Value == nil || list.NextLink != "" {
		return false, errors.New("Azure Container Apps Jobs inventory is incomplete")
	}
	for _, e := range list.Value {
		if !validExecution(s, e.ID) {
			return false, errors.New("Azure Container Apps Jobs inventory contains an unexpected execution")
		}
		if !terminal(e.Properties.Status) {
			return true, nil
		}
	}
	return false, nil
}

func lroPath(raw string, s settings) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "management.azure.com" || u.User != nil || u.Fragment != "" || u.RawPath != "" {
		return ""
	}
	p := strings.ToLower(u.Path)
	prefix := "/subscriptions/" + strings.ToLower(s.subscriptionID) + "/"
	if !strings.HasPrefix(p, prefix) {
		return ""
	}
	tail := strings.TrimPrefix(p, prefix)
	// ARM LRO endpoints can be resource-group/provider scoped or regional;
	// only a Microsoft.App operation path (or the exact execution) is read.
	if !validExecution(s, u.Path) && (!strings.Contains(tail, "/microsoft.app/") || !(strings.Contains(tail, "/operationresults/") || strings.Contains(tail, "/operationstatuses/"))) {
		return ""
	}
	return u.RequestURI()
}

func decodeExecution(body []byte, s settings) string {
	var e jobExecution
	if json.Unmarshal(body, &e) != nil || !validExecution(s, e.ID) || !strings.EqualFold(e.Name, filepath.Base(e.ID)) {
		return ""
	}
	return e.ID
}

func (a *armClient) start(ctx context.Context, s settings, jit string) (id string, uncertain bool, err error) {
	// Build from allowlisted image and constants, not provider/client template
	// fields. The only per-run input to Azure is the one-time JIT config.
	body, err := json.Marshal(map[string]any{"containers": []any{map[string]any{
		"name": "runner", "image": s.image, "resources": map[string]any{"cpu": 1, "memory": "2Gi"},
		"env": []any{map[string]string{"name": "UECB_JIT_CONFIG", "value": jit}},
	}}})
	if err != nil {
		return "", false, errors.New("cannot build Azure job start")
	}
	r, err := a.call(ctx, s, http.MethodPost, api(s.path()+"/start"), body)
	if err != nil {
		return "", true, err
	}
	if r.code == http.StatusOK || r.code == http.StatusAccepted {
		if id := decodeExecution(r.body, s); id != "" {
			return id, false, nil
		}
		path := lroPath(r.location, s)
		if r.code == http.StatusAccepted && path != "" {
			for i := 0; i < 6; i++ {
				select {
				case <-ctx.Done():
					return "", true, errors.New("Azure job start outcome was not confirmed")
				case <-time.After(time.Second):
				}
				result, err := a.call(ctx, s, http.MethodGet, path, nil)
				if err != nil {
					return "", true, err
				}
				if id := decodeExecution(result.body, s); result.code == http.StatusOK && id != "" {
					return id, false, nil
				}
				if result.code != http.StatusOK && result.code != http.StatusAccepted {
					break
				}
			}
		}
		return "", true, errors.New("Azure job start accepted without a confirmed execution handle")
	}
	uncertain = r.code >= 500 || r.code == http.StatusRequestTimeout
	return "", uncertain, fmt.Errorf("Azure job start rejected (HTTP %d)", r.code)
}

func (a *armClient) stop(ctx context.Context, s settings, id string) error {
	if !validExecution(s, id) {
		return errors.New("refusing to stop unrelated Azure job execution")
	}
	r, err := a.call(ctx, s, http.MethodGet, api(id), nil)
	if err != nil {
		return err
	}
	if r.code == http.StatusNotFound {
		return nil
	}
	var e jobExecution
	if r.code != http.StatusOK || json.Unmarshal(r.body, &e) != nil || !strings.EqualFold(e.ID, id) {
		return errors.New("cannot confirm Azure job execution for cleanup")
	}
	if terminal(e.Properties.Status) {
		return nil
	}
	r, err = a.call(ctx, s, http.MethodPost, api(id+"/stop"), nil)
	if err != nil {
		return err
	}
	switch r.code {
	case http.StatusOK, http.StatusAccepted, http.StatusNoContent, http.StatusNotFound:
		return nil
	}
	return fmt.Errorf("Azure job execution stop failed (HTTP %d)", r.code)
}
