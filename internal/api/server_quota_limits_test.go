package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	proxyconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/quotahistory"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestQuotaLimitsRouteListsOnlyTheKeysCredentials(t *testing.T) {
	server := newTestServerWithConfig(t, &proxyconfig.Config{SDKConfig: sdkconfig.SDKConfig{
		APIKeys:        []string{"mix-key", "work-key"},
		KeyCredentials: []proxyconfig.ClientKeyCredentials{{Key: "work-key", Credentials: []string{"claude-work-*"}}},
	}})
	server.UpdateClients(server.cfg)
	for _, record := range []*auth.Auth{
		{ID: "claude-work-a.json", FileName: "claude-work-a.json", Provider: "claude", Metadata: map[string]any{"email": "me@work.com", "organization_name": "Team A"}},
		{ID: "claude-work-b.json", FileName: "claude-work-b.json", Provider: "claude", Metadata: map[string]any{"email": "me@work.com", "organization_name": "Team B"}},
		{ID: "claude-personal.json", FileName: "claude-personal.json", Provider: "claude", Metadata: map[string]any{"email": "me@home.com", "organization_name": "me@home.com's Organization"}},
		{ID: "gemini-personal.json", FileName: "gemini-personal.json", Provider: "gemini"},
	} {
		record.Status = auth.StatusActive
		if _, errRegister := server.handlers.AuthManager.Register(context.Background(), record); errRegister != nil {
			t.Fatalf("Register(%s) error = %v", record.ID, errRegister)
		}
	}
	usedByAuth := map[string]int{"claude-work-a.json": 11, "claude-work-b.json": 22, "claude-personal.json": 33}
	server.quotaLimits = quotahistory.NewLimitReader(func(_ context.Context, a *auth.Auth, _ string, _ map[string]string) (int, []byte, error) {
		used := usedByAuth[a.ID]
		body, _ := json.Marshal(map[string]any{"five_hour": map[string]any{"utilization": used, "resets_at": "2026-11-26T16:50:00.5+00:00"}})
		return http.StatusOK, body, nil
	}, time.Minute, nil)

	get := func(t *testing.T, key string) quotaLimitsResponse {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/v1/quota-limits", nil)
		request.Header.Set("Authorization", "Bearer "+key)
		recorder := httptest.NewRecorder()
		server.engine.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
		}
		var response quotaLimitsResponse
		if errDecode := json.Unmarshal(recorder.Body.Bytes(), &response); errDecode != nil {
			t.Fatal(errDecode)
		}
		return response
	}

	work := get(t, "work-key")
	if work.Version != 1 || len(work.Accounts) != 2 {
		t.Fatalf("work key response = %+v, want two accounts", work)
	}
	if work.Accounts[0].Label != "Claude · me@work.com · Team A" || work.Accounts[1].Label != "Claude · me@work.com · Team B" {
		t.Fatalf("work labels = %q, %q", work.Accounts[0].Label, work.Accounts[1].Label)
	}
	want := quotahistory.LimitWindow{ID: "five-hour", Kind: "session", Label: "5-hour", UsedPercent: 22, ResetsAt: "2026-11-26T16:50:00Z"}
	if got := work.Accounts[1].Windows; len(got) != 1 || got[0] != want {
		t.Fatalf("Team B windows = %+v, want [%+v]", got, want)
	}

	mix := get(t, "mix-key")
	if len(mix.Accounts) != 3 {
		t.Fatalf("mix key accounts = %+v, want the three Claude credentials", mix.Accounts)
	}
	if mix.Accounts[0].Label != "Claude · me@home.com" {
		t.Fatalf("personal label = %q, want the default organization left out", mix.Accounts[0].Label)
	}

	request := httptest.NewRequest(http.MethodGet, "/v1/quota-limits", nil)
	recorder := httptest.NewRecorder()
	server.engine.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status without a key = %d, want 401", recorder.Code)
	}
}
