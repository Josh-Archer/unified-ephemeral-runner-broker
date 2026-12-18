package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// hostedMinutesServer serves one run whose jobs span two attempts and more
// than one page. Only GitHub-hosted runners are counted.
func hostedMinutesServer(t *testing.T, t0 time.Time, latest, older []map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/octo-user/priv-a/actions/runs":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"workflow_runs": []map[string]any{{"id": 7, "conclusion": "success"}},
			})
		case "/repos/octo-user/priv-a/actions/runs/7/jobs":
			jobs := latest
			if r.URL.Query().Get("filter") == "all" {
				jobs = append(append([]map[string]any(nil), older...), latest...)
			}
			perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
			if perPage <= 0 {
				perPage = 30
			}
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			if page <= 0 {
				page = 1
			}
			start := (page - 1) * perPage
			end := start + perPage
			if start > len(jobs) {
				start = len(jobs)
			}
			if end > len(jobs) {
				end = len(jobs)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(jobs), "jobs": jobs[start:end]})
		default:
			http.NotFound(w, r)
		}
	}))
}

func hostedJob(name string, start time.Time, d time.Duration) map[string]any {
	return map[string]any{"runner_name": name, "started_at": start, "completed_at": start.Add(d)}
}

func TestMonthlyHostedMinutesRoundsEachJobUpToWholeMinute(t *testing.T) {
	t0 := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	var jobs []map[string]any
	// 20 matrix shards of 61s each bill as 2 minutes apiece: 40 minutes.
	for i := range 20 {
		jobs = append(jobs, hostedJob(fmt.Sprintf("GitHub Actions %d", i), t0.Add(-time.Hour), 61*time.Second))
	}
	srv := hostedMinutesServer(t, t0, jobs, nil)
	defer srv.Close()
	c := NewClient(func(context.Context) (string, error) { return "tok", nil }, srv.Client())
	c.baseURL = srv.URL
	mins, err := c.MonthlyHostedMinutes(context.Background(), "octo-user/priv-a", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), t0)
	if err != nil {
		t.Fatal(err)
	}
	if mins != 40 {
		t.Fatalf("MonthlyHostedMinutes = %.2f, want 40 (GitHub bills each job rounded up to a whole minute)", mins)
	}
}

func TestMonthlyHostedMinutesCountsRerunAttempts(t *testing.T) {
	t0 := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	latest := []map[string]any{hostedJob("GitHub Actions 2", t0.Add(-30*time.Minute), 5*time.Minute)}
	older := []map[string]any{hostedJob("GitHub Actions 1", t0.Add(-2*time.Hour), 5*time.Minute)}
	srv := hostedMinutesServer(t, t0, latest, older)
	defer srv.Close()
	c := NewClient(func(context.Context) (string, error) { return "tok", nil }, srv.Client())
	c.baseURL = srv.URL
	mins, err := c.MonthlyHostedMinutes(context.Background(), "octo-user/priv-a", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), t0)
	if err != nil {
		t.Fatal(err)
	}
	if mins != 10 {
		t.Fatalf("MonthlyHostedMinutes = %.2f, want 10 (both attempts were billed)", mins)
	}
}

func TestMonthlyHostedMinutesPagesJobsBeyondOneHundred(t *testing.T) {
	t0 := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	var jobs []map[string]any
	for i := range 150 {
		jobs = append(jobs, hostedJob(fmt.Sprintf("GitHub Actions %d", i), t0.Add(-time.Hour), time.Minute))
	}
	srv := hostedMinutesServer(t, t0, jobs, nil)
	defer srv.Close()
	c := NewClient(func(context.Context) (string, error) { return "tok", nil }, srv.Client())
	c.baseURL = srv.URL
	mins, err := c.MonthlyHostedMinutes(context.Background(), "octo-user/priv-a", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), t0)
	if err != nil {
		t.Fatal(err)
	}
	if mins != 150 {
		t.Fatalf("MonthlyHostedMinutes = %.2f, want 150 (matrix run has 150 hosted jobs)", mins)
	}
}

// GitHub run objects embed repository and head_repository and are ~15 KB
// each. A 100-run page is ~1.5 MB, past the client's 1 MiB body cap, so the
// page must be small enough to decode.
func TestMonthlyHostedMinutesRunsPageFitsResponseCap(t *testing.T) {
	t0 := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	filler := strings.Repeat("x", 15<<10)
	const runs = 120
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/octo-user/priv-a/actions/runs":
			perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			if perPage <= 0 {
				perPage = 30
			}
			if page <= 0 {
				page = 1
			}
			var out []map[string]any
			for id := (page-1)*perPage + 1; id <= page*perPage && id <= runs; id++ {
				out = append(out, map[string]any{"id": id, "conclusion": "success", "repository": map[string]any{"description": filler}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": runs, "workflow_runs": out})
		case strings.HasPrefix(r.URL.Path, "/repos/octo-user/priv-a/actions/runs/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1, "jobs": []map[string]any{
				hostedJob("GitHub Actions 1", t0.Add(-time.Hour), 30*time.Second),
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := NewClient(func(context.Context) (string, error) { return "tok", nil }, srv.Client())
	c.baseURL = srv.URL
	mins, err := c.MonthlyHostedMinutes(context.Background(), "octo-user/priv-a", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), t0)
	if err != nil {
		t.Fatalf("MonthlyHostedMinutes error = %v (runs page exceeded the response cap)", err)
	}
	if mins != runs {
		t.Fatalf("MonthlyHostedMinutes = %.2f, want %d", mins, runs)
	}
}
