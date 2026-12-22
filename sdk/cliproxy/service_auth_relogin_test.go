package cliproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	internalregistry "github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// A new upload over a credential that stopped working must register it fresh
// through the production server pipeline, like deleting the old file first.
func TestUploadOverUnusableCredential_RegistersFreshThroughServerPipeline(t *testing.T) {
	authDir := t.TempDir()
	fileName := "codex-relogin.json"
	filePath := filepath.Join(authDir, fileName)
	if errWrite := os.WriteFile(filePath, []byte(`{"type":"codex","email":"user@example.com","access_token":"old-access","refresh_token":"old-refresh"}`), 0o600); errWrite != nil {
		t.Fatalf("write auth file: %v", errWrite)
	}

	reg := internalregistry.GetGlobalRegistry()
	reg.UnregisterClient(fileName)
	t.Cleanup(func() { reg.UnregisterClient(fileName) })

	hashedSecret, errHash := bcrypt.GenerateFromPassword([]byte("test-secret"), bcrypt.DefaultCost)
	if errHash != nil {
		t.Fatalf("bcrypt hash failed: %v", errHash)
	}
	cfg := &config.Config{
		AuthDir: authDir,
		RemoteManagement: config.RemoteManagement{
			SecretKey:   string(hashedSecret),
			AllowRemote: true,
		},
	}
	service, errBuild := NewBuilder().WithConfig(cfg).WithConfigPath(filepath.Join(authDir, "config.yaml")).Build()
	if errBuild != nil {
		t.Fatalf("Build() failed: %v", errBuild)
	}
	server := api.NewServer(service.cfg, service.coreManager, service.accessManager, service.configPath, service.serverOptions...)

	old := &coreauth.Auth{
		ID:            fileName,
		FileName:      fileName,
		Provider:      "codex",
		Status:        coreauth.StatusError,
		StatusMessage: "unauthorized",
		Unavailable:   true,
		LastError:     &coreauth.Error{Code: "unauthorized", Message: "unauthorized", HTTPStatus: http.StatusUnauthorized},
		Attributes:    map[string]string{"path": filePath},
		Metadata:      map[string]any{"type": "codex", "email": "user@example.com", "access_token": "old-access", "refresh_token": "old-refresh"},
	}
	registered, errRegister := service.coreManager.Register(context.Background(), old)
	if errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v0/management/auth-files?name="+fileName, strings.NewReader(`{"type":"codex","email":"user@example.com","access_token":"new-access","refresh_token":"new-refresh"}`))
	req.Header.Set("Authorization", "Bearer test-secret")
	req.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload status = %d, body = %s", rec.Code, rec.Body.String())
	}

	after, ok := service.coreManager.GetByID(fileName)
	if !ok {
		t.Fatal("uploaded credential is not registered")
	}
	if after.RegistrationEpoch <= registered.RegistrationEpoch {
		t.Fatalf("registration epoch = %d, want a fresh registration after %d", after.RegistrationEpoch, registered.RegistrationEpoch)
	}
	if after.Status != coreauth.StatusActive || after.Unavailable || after.LastError != nil {
		t.Fatalf("uploaded state = status %q unavailable %v lastErr %v, want a clean active credential", after.Status, after.Unavailable, after.LastError)
	}
	if got, _ := after.Metadata["access_token"].(string); got != "new-access" {
		t.Fatalf("runtime access token = %q, want the upload", got)
	}
	if len(reg.GetModelsForClient(fileName)) == 0 {
		t.Fatal("expected models registered for the replaced credential")
	}
}
