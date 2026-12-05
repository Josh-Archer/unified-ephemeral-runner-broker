package api

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
)

func TestRollingDayStartAdmissionDoesNotBlockUncappedLocalBackend(t *testing.T) {
	f, err := store.NewFile(filepath.Join(t.TempDir(), "allocations.json"))
	if err != nil {
		t.Fatal(err)
	}
	a := newBackendAdmission(f)
	cfg := model.BackendConfig{RateLimit: model.RateLimitConfig{RollingDayStarts: 5}}
	now := time.Now()
	for range 5 {
		if d := a.allow("shell", "cloud", cfg, now, false, true); !d.Allowed {
			t.Fatalf("start denied: %+v", d)
		}
	}
	if d := a.allow("shell", "cloud", cfg, now, false, true); d.Allowed || d.Reason != "rate-limited" {
		t.Fatalf("sixth start not throttled: %+v", d)
	}
	if d := a.allow("shell", "local", model.BackendConfig{}, now, false, true); !d.Allowed {
		t.Fatalf("local fallback denied: %+v", d)
	}
	if d := newBackendAdmission(nil).allow("shell", "cloud", cfg, now, false, true); d.Allowed {
		t.Fatalf("missing ledger allowed a start: %+v", d)
	}
}
