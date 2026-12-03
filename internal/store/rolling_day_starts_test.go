package store

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRollingDayStartCapConcurrentAndAcrossRestart(t *testing.T) {
	p := filepath.Join(t.TempDir(), "allocations.json")
	f, err := NewFile(p)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	const key = "large/cloud-run"
	for i := 0; i < 10; i++ {
		if ok, err := f.AdmitRollingDayStart(key, 5, now, false); err != nil || !ok {
			t.Fatalf("preflight=%v %v", ok, err)
		}
	}
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := f.AdmitRollingDayStart(key, 5, now, true)
			if err != nil {
				t.Error(err)
			}
			if ok {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := allowed.Load(); got != 5 {
		t.Fatalf("starts=%d", got)
	}
	f, err = NewFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.AdmitRollingDayStart(key, 5, now.Add(24*time.Hour-time.Nanosecond), true); err != nil || ok {
		t.Fatalf("restart/refill=%v %v", ok, err)
	}
	if ok, err := f.AdmitRollingDayStart(key, 5, now.Add(24*time.Hour), true); err != nil || !ok {
		t.Fatalf("rollover=%v %v", ok, err)
	}
}

func TestRollingDayStartFailsClosedOnLedgerErrors(t *testing.T) {
	p := filepath.Join(t.TempDir(), "allocations.json")
	f, err := NewFile(p)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err = os.WriteFile(p+".rolling-day-starts.json", []byte("null"), 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.AdmitRollingDayStart("large/cloud", 5, now, true); ok || err == nil {
		t.Fatalf("corrupt ledger=%v %v", ok, err)
	}
	if err = os.Remove(p + ".rolling-day-starts.json"); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(p+".rolling-day-starts.json.tmp", 0700); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.AdmitRollingDayStart("large/cloud", 5, now, true); ok || err == nil {
		t.Fatalf("write failure=%v %v", ok, err)
	}
}
