package store

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

// HostedHold counts one GitHub-hosted job against the shared fleet limit. A
// hosted job is not launched by the broker, so it has no allocation record or
// provider resource. The hold exists from the job's queued event until its
// completed event, or until ExpiresAt when that event is lost.
type HostedHold struct {
	Key        string         `json:"key"`
	Repository string         `json:"repository"`
	JobID      int64          `json:"jobId"`
	Pool       model.PoolName `json:"pool"`
	CreatedAt  time.Time      `json:"createdAt"`
	ExpiresAt  time.Time      `json:"expiresAt"`
}

// HostedHoldKey identifies a workflow job across repositories.
func HostedHoldKey(repository string, jobID int64) string {
	return fmt.Sprintf("%s#%d", strings.ToLower(strings.TrimSpace(repository)), jobID)
}

func (h HostedHold) activeAt(now time.Time) bool {
	return h.ExpiresAt.After(now)
}

func countActiveHolds(holds map[string]HostedHold, now time.Time) int {
	n := 0
	for _, hold := range holds {
		if hold.activeAt(now) {
			n++
		}
	}
	return n
}

// pruneHolds drops expired holds and reports whether any were removed.
func pruneHolds(holds map[string]HostedHold, now time.Time) bool {
	removed := false
	for key, hold := range holds {
		if !hold.activeAt(now) {
			delete(holds, key)
			removed = true
		}
	}
	return removed
}

// activeHolds returns the unexpired holds, oldest first.
func activeHolds(holds map[string]HostedHold, now time.Time) []HostedHold {
	out := make([]HostedHold, 0, len(holds))
	for _, hold := range holds {
		if hold.activeAt(now) {
			out = append(out, hold)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].Key < out[j].Key
	})
	return out
}
