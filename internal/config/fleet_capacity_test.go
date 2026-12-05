package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFleetCapacityConfig(t *testing.T) {
	for _, limit := range []int{0, 16, -1} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "broker.yaml")
			data := fmt.Sprintf("broker:\n  maxConcurrentRunners: %d\n", limit)
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, _, err := LoadServing(path)
			if limit < 0 {
				if err == nil || !strings.Contains(err.Error(), "broker.maxConcurrentRunners") {
					t.Fatalf("expected fatal fleet limit validation, got %v", err)
				}
				return
			}
			if err != nil || cfg.Broker.MaxConcurrentRunners != limit {
				t.Fatalf("maxConcurrentRunners = %d, error = %v", cfg.Broker.MaxConcurrentRunners, err)
			}
		})
	}
}
