package quotahistory

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// LimitWindow is one quota window in the shape of T3 Code's HTTP quota source
// (version 1): kind is session, weekly, monthly or other.
type LimitWindow struct {
	ID          string  `json:"id"`
	Kind        string  `json:"kind"`
	Label       string  `json:"label"`
	UsedPercent float64 `json:"usedPercent"`
	ResetsAt    string  `json:"resetsAt,omitempty"`
}

// Limits is one credential's current quota windows.
type Limits struct {
	Windows []LimitWindow
	// Plan is the subscription the usage endpoint reports, when it reports one.
	Plan string
}

// SupportsLimits reports whether the credential's provider has a usage endpoint to read.
func SupportsLimits(auth *coreauth.Auth) bool {
	if auth == nil {
		return false
	}
	_, ok := usageSources[strings.ToLower(strings.TrimSpace(auth.Provider))]
	return ok
}

// LimitReader reads credentials' current quota windows on demand. A reading is reused
// for maxAge, and concurrent reads of one credential share one upstream request, so
// several clients polling at once cost one request per credential.
type LimitReader struct {
	fetch  FetchFunc
	now    func() time.Time
	maxAge time.Duration

	mu      sync.Mutex
	entries map[string]*limitEntry
}

type limitEntry struct {
	mu sync.Mutex
	// readAt is the last attempt, successful or not.
	readAt time.Time
	limits Limits
	ok     bool
}

// NewLimitReader returns a reader that reuses readings for maxAge.
func NewLimitReader(fetch FetchFunc, maxAge time.Duration, now func() time.Time) *LimitReader {
	if now == nil {
		now = time.Now
	}
	return &LimitReader{fetch: fetch, now: now, maxAge: maxAge, entries: make(map[string]*limitEntry)}
}

// Read returns the credential's quota windows. A failed read keeps the last good
// reading; ok is false only when the credential was never read successfully.
func (r *LimitReader) Read(ctx context.Context, auth *coreauth.Auth) (Limits, bool) {
	if r == nil || auth == nil {
		return Limits{}, false
	}
	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	source, okSource := usageSources[provider]
	if !okSource || r.fetch == nil {
		return Limits{}, false
	}
	entry := r.entry(auth.ID)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if !entry.readAt.IsZero() && r.now().Sub(entry.readAt) < r.maxAge {
		return entry.limits, entry.ok
	}
	status, body, errFetch := r.fetch(ctx, auth, source.url, source.header(auth))
	if ctx.Err() != nil {
		return entry.limits, entry.ok
	}
	entry.readAt = r.now()
	if errFetch != nil || status < http.StatusOK || status >= http.StatusMultipleChoices {
		return entry.limits, entry.ok
	}
	limits, errParse := parseLimits(provider, body)
	if errParse != nil {
		return entry.limits, entry.ok
	}
	entry.limits, entry.ok = limits, true
	return limits, true
}

func (r *LimitReader) entry(id string) *limitEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.entries[id]
	if entry == nil {
		entry = &limitEntry{}
		r.entries[id] = entry
	}
	return entry
}

func parseLimits(provider string, body []byte) (Limits, error) {
	switch provider {
	case "claude":
		return parseClaudeLimits(body)
	case "codex":
		return parseCodexLimits(body)
	}
	return Limits{}, fmt.Errorf("no quota windows for provider %q", provider)
}

// claudeLimitWindows lists the windows read from top-level usage keys, in display order.
var claudeLimitWindows = []struct{ key, id, kind, label string }{
	{key: "five_hour", id: "five-hour", kind: "session", label: "5-hour"},
	{key: "seven_day", id: "seven-day", kind: "weekly", label: "7-day"},
	{key: "seven_day_opus", id: "seven-day-opus", kind: "weekly", label: "7-day Opus"},
	{key: "seven_day_sonnet", id: "seven-day-sonnet", kind: "weekly", label: "7-day Sonnet"},
}

var nonSlugChars = regexp.MustCompile(`[^a-z0-9]+`)

// parseClaudeLimits reads the account-wide windows, then the model-scoped weekly
// limits (such as Fable) from the `limits` list.
func parseClaudeLimits(body []byte) (Limits, error) {
	var payload map[string]any
	if errUnmarshal := json.Unmarshal(body, &payload); errUnmarshal != nil {
		return Limits{}, fmt.Errorf("decode claude usage: %w", errUnmarshal)
	}
	limits := Limits{Windows: []LimitWindow{}}
	seen := make(map[string]struct{})
	add := func(window LimitWindow) {
		if _, dup := seen[window.ID]; dup {
			return
		}
		seen[window.ID] = struct{}{}
		limits.Windows = append(limits.Windows, window)
	}
	for _, spec := range claudeLimitWindows {
		fields := objectValue(payload[spec.key])
		used, ok := numberValue(fields["utilization"])
		if !ok {
			continue
		}
		add(LimitWindow{ID: spec.id, Kind: spec.kind, Label: spec.label, UsedPercent: clampPercent(used), ResetsAt: isoTime(fields["resets_at"])})
	}
	scoped, _ := payload["limits"].([]any)
	for _, raw := range scoped {
		limit := objectValue(raw)
		if kind, _ := limit["kind"].(string); kind != "weekly_scoped" {
			continue
		}
		name, _ := objectValue(objectValue(limit["scope"])["model"])["display_name"].(string)
		name = strings.TrimSpace(name)
		used, ok := numberValue(limit["percent"])
		if name == "" || !ok {
			continue
		}
		slug := strings.Trim(nonSlugChars.ReplaceAllString(strings.ToLower(name), "-"), "-")
		add(LimitWindow{ID: "seven-day-" + slug, Kind: "weekly", Label: "7-day " + name, UsedPercent: clampPercent(used), ResetsAt: isoTime(limit["resets_at"])})
	}
	return limits, nil
}

// parseCodexLimits reads the main rate_limit, classified like the history poller.
func parseCodexLimits(body []byte) (Limits, error) {
	var payload map[string]any
	if errUnmarshal := json.Unmarshal(body, &payload); errUnmarshal != nil {
		return Limits{}, fmt.Errorf("decode codex usage: %w", errUnmarshal)
	}
	limits := Limits{Windows: []LimitWindow{}}
	if plan, ok := firstValue(payload, "plan_type", "planType").(string); ok {
		limits.Plan = strings.TrimSpace(plan)
	}
	rateLimit := objectValue(firstValue(payload, "rate_limit", "rateLimit"))
	if rateLimit == nil {
		return limits, nil
	}
	fiveHour, secondary := classifyCodexWindows(rateLimit)
	limitReached := truthy(firstValue(rateLimit, "limit_reached", "limitReached")) || rateLimit["allowed"] == false
	addCodex := func(window map[string]any, id, kind, label string) {
		remaining, ok := codexRemaining(window, limitReached)
		if !ok {
			return
		}
		limits.Windows = append(limits.Windows, LimitWindow{ID: id, Kind: kind, Label: label, UsedPercent: 100 - remaining, ResetsAt: codexResetsAt(window)})
	}
	addCodex(fiveHour, "five-hour", "session", "5-hour")
	if isCodexMonthlyWindow(secondary) {
		addCodex(secondary, "monthly", "monthly", "Monthly")
	} else {
		addCodex(secondary, "weekly", "weekly", "Weekly")
	}
	return limits, nil
}

func codexResetsAt(window map[string]any) string {
	if resetAt, ok := numberValue(firstValue(window, "reset_at", "resetAt")); ok && resetAt > 0 {
		return time.Unix(int64(resetAt), 0).UTC().Format(time.RFC3339)
	}
	return ""
}

// isoTime normalizes an RFC 3339 timestamp to UTC; anything else is dropped.
func isoTime(value any) string {
	text, _ := value.(string)
	parsed, errParse := time.Parse(time.RFC3339Nano, strings.TrimSpace(text))
	if errParse != nil {
		return ""
	}
	return parsed.UTC().Format(time.RFC3339)
}

func clampPercent(value float64) float64 {
	return math.Max(0, math.Min(100, value))
}
