package gcpcloudbuild

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
)

func (c *lifecycle) requestDigest(body []byte) [32]byte {
	return sha256.Sum256(append([]byte(providerOrigin+c.base()+"\x00"), body...))
}

// workerStatus is intentionally stricter than observation or cancellation.
// No field other than documented output-only metadata may differ from the
// canonical request whose digest was durably claimed before Build Create.
// A rollout must first check Google's actual response shape; new or
// normalized fields fail closed until independently reviewed.
func (c *lifecycle) workerStatus(ctx context.Context, id, attempt string, expected [32]byte) (buildRef, error) {
	if !objectID.MatchString(id) || !objectID.MatchString(attempt) || expected == ([32]byte{}) {
		return buildRef{}, ErrUnverified
	}
	var raw json.RawMessage
	if err := sendOnce(ctx, c, http.MethodGet, c.base()+"/"+id, nil, &raw); err != nil {
		return buildRef{}, ErrUnverified
	}
	var b buildRef
	if json.Unmarshal(raw, &b) != nil || b.ID != id || !c.exact(b, attempt) {
		return buildRef{}, ErrUnverified
	}
	var spec map[string]any
	if json.Unmarshal(raw, &spec) != nil {
		return buildRef{}, ErrUnverified
	}
	for _, field := range []string{
		"name", "id", "projectId", "status", "statusDetail", "results", "createTime",
		"startTime", "finishTime", "sourceProvenance", "logUrl", "timing", "approval", "warnings", "failureInfo",
	} {
		delete(spec, field)
	}
	steps, ok := spec["steps"].([]any)
	if !ok || len(steps) != 1 {
		return buildRef{}, ErrUnverified
	}
	step, ok := steps[0].(map[string]any)
	if !ok || step["name"] != c.image {
		return buildRef{}, ErrUnverified
	}
	for _, field := range []string{"status", "timing", "pullTiming", "exitCode"} {
		delete(step, field)
	}
	bits, err := json.Marshal(spec)
	if err != nil || c.requestDigest(bits) != expected {
		return buildRef{}, ErrUnverified
	}
	return b, nil
}
