package quotahistory

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestParseClaudeLimitsReadsWindowsAndScopedModels(t *testing.T) {
	body := []byte(`{
		"five_hour": {"utilization": 11, "resets_at": "2026-11-26T16:50:00.123456+00:00"},
		"seven_day": {"utilization": 82.5, "resets_at": "2026-12-01T20:00:00+00:00"},
		"seven_day_opus": null,
		"limits": [
			{"kind": "weekly_scoped", "percent": 0, "resets_at": "2026-12-01T20:00:00+00:00", "scope": {"model": {"display_name": "Fable 5"}}},
			{"kind": "other", "percent": 50}
		]
	}`)
	got, errParse := parseLimits("claude", body)
	if errParse != nil {
		t.Fatal(errParse)
	}
	want := []LimitWindow{
		{ID: "five-hour", Kind: "session", Label: "5-hour", UsedPercent: 11, ResetsAt: "2026-11-26T16:50:00Z"},
		{ID: "seven-day", Kind: "weekly", Label: "7-day", UsedPercent: 82.5, ResetsAt: "2026-12-01T20:00:00Z"},
		{ID: "seven-day-fable-5", Kind: "weekly", Label: "7-day Fable 5", UsedPercent: 0, ResetsAt: "2026-12-01T20:00:00Z"},
	}
	if !reflect.DeepEqual(got.Windows, want) {
		t.Fatalf("windows = %+v\nwant %+v", got.Windows, want)
	}
}

func TestParseCodexLimitsReadsPlanAndWindows(t *testing.T) {
	body := []byte(`{"plan_type": "plus", "rate_limit": {
		"primary_window": {"used_percent": 4, "limit_window_seconds": 18000, "reset_at": 1764172620},
		"secondary_window": {"used_percent": 25, "limit_window_seconds": 604800, "reset_at": 1764669360}
	}}`)
	got, errParse := parseLimits("codex", body)
	if errParse != nil {
		t.Fatal(errParse)
	}
	want := Limits{Plan: "plus", Windows: []LimitWindow{
		{ID: "five-hour", Kind: "session", Label: "5-hour", UsedPercent: 4, ResetsAt: "2025-11-26T15:57:00Z"},
		{ID: "weekly", Kind: "weekly", Label: "Weekly", UsedPercent: 25, ResetsAt: "2025-12-02T09:56:00Z"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("limits = %+v\nwant %+v", got, want)
	}
}

func TestLimitReaderReusesReadingsAndKeepsTheLastGoodOne(t *testing.T) {
	now := time.Unix(1764100000, 0)
	var calls atomic.Int32
	fail := false
	reader := NewLimitReader(func(context.Context, *coreauth.Auth, string, map[string]string) (int, []byte, error) {
		calls.Add(1)
		if fail {
			return 0, nil, errors.New("upstream down")
		}
		return http.StatusOK, []byte(`{"five_hour": {"utilization": 40}}`), nil
	}, time.Minute, func() time.Time { return now })
	auth := &coreauth.Auth{ID: "claude-a.json", Provider: "claude"}

	first, ok := reader.Read(context.Background(), auth)
	if !ok || len(first.Windows) != 1 || first.Windows[0].UsedPercent != 40 {
		t.Fatalf("first read = %+v, %v", first, ok)
	}
	if _, ok = reader.Read(context.Background(), auth); !ok || calls.Load() != 1 {
		t.Fatalf("second read within max age made %d upstream calls, want 1", calls.Load())
	}

	now = now.Add(2 * time.Minute)
	fail = true
	kept, ok := reader.Read(context.Background(), auth)
	if !ok || calls.Load() != 2 || !reflect.DeepEqual(kept, first) {
		t.Fatalf("failed read = %+v, %v after %d calls, want the last good reading", kept, ok, calls.Load())
	}

	if _, ok = reader.Read(context.Background(), &coreauth.Auth{ID: "claude-b.json", Provider: "claude"}); ok {
		t.Fatal("a credential that never read successfully must report ok=false")
	}
}
