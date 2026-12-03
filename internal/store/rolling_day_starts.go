package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// AdmitRollingDayStart checks or reserves a cold launch against a rolling 24-hour
// window. The File state store requires one broker writer; its mutex serializes
// callers. Reservations are persisted before the provider is contacted and are
// not refunded on ambiguous provider responses or failed starts.
func (f *File) AdmitRollingDayStart(key string, limit int, now time.Time, consume bool) (bool, error) {
	if key == "" || limit <= 0 || now.IsZero() {
		return false, fmt.Errorf("invalid rolling-day start reservation")
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	path := f.path + ".rolling-day-starts.json"
	history := make(map[string][]time.Time)
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &history); err != nil {
			return false, fmt.Errorf("decode start ledger: %w", err)
		}
		if history == nil {
			return false, fmt.Errorf("invalid start ledger")
		}
	} else if !os.IsNotExist(err) {
		return false, fmt.Errorf("read start ledger: %w", err)
	}
	cutoff := now.Add(-24 * time.Hour)
	var recent []time.Time
	for _, t := range history[key] {
		if t.IsZero() {
			return false, fmt.Errorf("invalid start timestamp")
		}
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}
	if len(recent) >= limit {
		return false, nil
	}
	if !consume {
		return true, nil
	}
	history[key] = append(recent, now.UTC())
	data, err := json.Marshal(history)
	if err != nil {
		return false, fmt.Errorf("encode start ledger: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, fmt.Errorf("create start ledger directory: %w", err)
	}
	if err := writeFileAtomic(path, data, 0o600); err != nil {
		return false, fmt.Errorf("persist start reservation: %w", err)
	}
	return true, nil
}
