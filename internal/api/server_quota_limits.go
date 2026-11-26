package api

import (
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/quotahistory"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// quotaLimitsMaxAge is how long one upstream usage reading is reused, so several
// clients or keys polling at once cost one request per credential.
const quotaLimitsMaxAge = time.Minute

type quotaLimitsAccount struct {
	ID      string                     `json:"id"`
	Label   string                     `json:"label"`
	Windows []quotahistory.LimitWindow `json:"windows"`
}

type quotaLimitsResponse struct {
	Version  int                  `json:"version"`
	Accounts []quotaLimitsAccount `json:"accounts"`
}

// serveQuotaLimits returns the current quota windows of the Claude and Codex
// credentials the calling client key may use (all of them for an unscoped key), in
// the format of T3 Code's HTTP quota source (version 1).
//
// Endpoint:
//
//	GET /v1/quota-limits
func (s *Server) serveQuotaLimits(c *gin.Context) {
	response := quotaLimitsResponse{Version: 1, Accounts: []quotaLimitsAccount{}}
	if s.handlers == nil || s.handlers.AuthManager == nil || s.quotaLimits == nil {
		c.JSON(http.StatusOK, response)
		return
	}
	ctx := c.Request.Context()
	scope := coreauth.AuthIDScopeFromContext(ctx)
	var auths []*coreauth.Auth
	for _, auth := range s.handlers.AuthManager.List() {
		if auth == nil || auth.Disabled || auth.Status == coreauth.StatusDisabled || coreauth.IsConfigAPIKeyAuth(auth) {
			continue
		}
		if !quotahistory.SupportsLimits(auth) || !scope.Allows(auth.ID) {
			continue
		}
		auths = append(auths, auth)
	}
	accounts := make([]quotaLimitsAccount, len(auths))
	var wg sync.WaitGroup
	for i, auth := range auths {
		wg.Add(1)
		go func(i int, auth *coreauth.Auth) {
			defer wg.Done()
			limits, ok := s.quotaLimits.Read(ctx, auth)
			label := quotaLimitsLabel(auth, limits.Plan)
			if !ok {
				label += " (unavailable)"
			}
			windows := limits.Windows
			if windows == nil {
				windows = []quotahistory.LimitWindow{}
			}
			accounts[i] = quotaLimitsAccount{ID: quotaLimitsAccountID(auth), Label: label, Windows: windows}
		}(i, auth)
	}
	wg.Wait()
	sort.SliceStable(accounts, func(i, j int) bool { return accounts[i].Label < accounts[j].Label })
	response.Accounts = accounts
	c.JSON(http.StatusOK, response)
}

// quotaLimitsAccountID is the credential name the credentials list reports.
func quotaLimitsAccountID(auth *coreauth.Auth) string {
	if name := strings.TrimSpace(auth.FileName); name != "" {
		return name
	}
	return auth.ID
}

// quotaLimitsLabel names the account as "Provider · email · organization · plan". The
// organization tells apart Claude accounts that share one login, and is left out when
// it is only the login's default organization.
func quotaLimitsLabel(auth *coreauth.Auth, plan string) string {
	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	parts := []string{strings.ToUpper(provider[:1]) + provider[1:]}
	email := quotaLimitsMetadata(auth, "email")
	if email != "" {
		parts = append(parts, email)
	} else {
		parts = append(parts, quotaLimitsAccountID(auth))
	}
	if org := quotaLimitsMetadata(auth, "organization_name"); org != "" && (email == "" || !strings.Contains(org, email)) {
		parts = append(parts, org)
	}
	if plan = strings.TrimSpace(plan); plan != "" {
		parts = append(parts, strings.ToUpper(plan[:1])+plan[1:])
	}
	return strings.Join(parts, " · ")
}

func quotaLimitsMetadata(auth *coreauth.Auth, key string) string {
	if auth.Metadata == nil {
		return ""
	}
	value, _ := auth.Metadata[key].(string)
	return strings.TrimSpace(value)
}
