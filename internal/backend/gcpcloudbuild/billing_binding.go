package gcpcloudbuild

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

const billingOrigin = "https://cloudbilling.googleapis.com"
const maxBillingInfoBytes = 16 << 10

// verifyBillingBinding independently checks the exact project's current payer.
// It provides no historical coverage, free-tier entitlement or egress proof;
// the separate reviewed account proof and durable hold are still mandatory.
func (c *lifecycle) verifyBillingBinding(ctx context.Context, account string) error {
	if !projectID.MatchString(c.project) || !accountID.MatchString(account) {
		return ErrUnverified
	}
	expectedName := "projects/" + c.project + "/billingInfo"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, billingOrigin+"/v1/"+expectedName, nil)
	if err != nil {
		return ErrUnverified
	}
	token, err := c.tokens.Token(ctx)
	if err != nil || len(token) > 8192 || !shieldedToken.MatchString(token) || ctx.Err() != nil {
		return ErrUnverified
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.client.Do(req)
	if err != nil {
		return ErrUnverified
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ErrUnverified
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBillingInfoBytes+1))
	if err != nil || len(body) > maxBillingInfoBytes || !matchesBillingInfo(body, expectedName, c.project, account) {
		return ErrUnverified
	}
	return nil
}

// A project payer change must never be silently accepted from an incomplete,
// duplicate, unrelated, or oddly typed response. Keep response content private.
func matchesBillingInfo(body []byte, expectedName, project, account string) bool {
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	if tok, err := decoder.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool, 4)
	for decoder.More() {
		tok, err := decoder.Token()
		key, ok := tok.(string)
		if err != nil || !ok || seen[key] {
			return false
		}
		seen[key] = true
		switch key {
		case "name", "projectId", "billingAccountName":
			expected := map[string]string{"name": expectedName, "projectId": project, "billingAccountName": account}[key]
			var observed string
			if err := decoder.Decode(&observed); err != nil || observed != expected {
				return false
			}
		case "billingEnabled":
			var enabled bool
			if err := decoder.Decode(&enabled); err != nil || !enabled {
				return false
			}
		default:
			return false
		}
	}
	if tok, err := decoder.Token(); err != nil || tok != json.Delim('}') || len(seen) != 4 {
		return false
	}
	_, err := decoder.Token()
	return err == io.EOF
}
