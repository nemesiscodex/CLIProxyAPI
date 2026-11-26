package management

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestListAuthFiles_ListsClaudeOrganizationAsWorkspace(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")

	authDir := t.TempDir()
	fileName := "claude-a-user@example.com.json"
	filePath := filepath.Join(authDir, fileName)
	if errWrite := os.WriteFile(filePath, []byte(`{"type":"claude","email":"user@example.com"}`), 0o600); errWrite != nil {
		t.Fatalf("failed to write auth file: %v", errWrite)
	}
	manager := coreauth.NewManager(nil, nil, nil)
	record := &coreauth.Auth{
		ID:         fileName,
		FileName:   fileName,
		Provider:   "claude",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"path": filePath},
		Metadata: map[string]any{
			"type":              "claude",
			"email":             "user@example.com",
			"organization_uuid": "org-1",
			"organization_name": "Team One",
		},
	}
	if _, errRegister := manager.Register(context.Background(), record); errRegister != nil {
		t.Fatalf("failed to register auth record: %v", errRegister)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)
	h.tokenStore = &memoryAuthStore{}

	entry := firstAuthFileEntry(t, h)
	if got := entry["organization_uuid"]; got != "org-1" {
		t.Fatalf("organization_uuid = %#v, want org-1", got)
	}
	if got := entry["organization_name"]; got != "Team One" {
		t.Fatalf("organization_name = %#v, want Team One", got)
	}
	idToken, _ := entry["id_token"].(map[string]any)
	if got := idToken["chatgpt_account_id"]; got != "org-1" {
		t.Fatalf("id_token.chatgpt_account_id = %#v, want org-1", got)
	}
}
