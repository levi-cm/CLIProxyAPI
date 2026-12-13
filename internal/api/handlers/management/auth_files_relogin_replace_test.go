package management

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const reloginTestFileName = "claude-user@example.com.json"

// setupReloginCredential writes an existing Claude credential with a user
// setting, registers it with a refresh scheduled far ahead, and optionally puts
// it into a failed state.
func setupReloginCredential(t *testing.T, failing bool) (*Handler, *coreauth.Manager, string, *coreauth.Auth) {
	t.Helper()
	authDir := t.TempDir()
	path := filepath.Join(authDir, reloginTestFileName)
	raw, errMarshal := json.Marshal(map[string]any{
		"type":          "claude",
		"email":         "user@example.com",
		"access_token":  "old-access",
		"refresh_token": "old-refresh",
		"note":          "keep me",
	})
	if errMarshal != nil {
		t.Fatalf("marshal old credential: %v", errMarshal)
	}
	if errWrite := os.WriteFile(path, raw, 0o600); errWrite != nil {
		t.Fatalf("write old credential: %v", errWrite)
	}

	manager := coreauth.NewManager(nil, nil, nil)
	h := NewHandler(&config.Config{AuthDir: authDir}, "", manager)
	ctx := context.Background()
	if errRegister := h.registerAuthFromFile(ctx, path, nil); errRegister != nil {
		t.Fatalf("register old credential: %v", errRegister)
	}
	existing, ok := manager.GetByID(reloginTestFileName)
	if !ok {
		t.Fatalf("old credential not registered under %q", reloginTestFileName)
	}
	updated := existing.Clone()
	updated.NextRefreshAfter = time.Now().Add(24 * time.Hour)
	if failing {
		updated.Status = coreauth.StatusError
		updated.Unavailable = true
		updated.StatusMessage = "unauthorized"
		updated.LastError = &coreauth.Error{Code: "unauthorized", Message: "unauthorized", HTTPStatus: 401}
	}
	if _, errUpdate := manager.Update(ctx, updated); errUpdate != nil {
		t.Fatalf("update old credential: %v", errUpdate)
	}
	existing, _ = manager.GetByID(reloginTestFileName)
	return h, manager, path, existing
}

func newReloginRecord() *coreauth.Auth {
	storage := &claude.ClaudeTokenStorage{
		AccessToken:  "new-access",
		RefreshToken: "new-refresh",
		Email:        "user@example.com",
		Expire:       time.Now().Add(8 * time.Hour).UTC().Format(time.RFC3339),
	}
	return &coreauth.Auth{
		ID:       reloginTestFileName,
		Provider: "claude",
		FileName: reloginTestFileName,
		Storage:  storage,
		Metadata: map[string]any{"email": storage.Email},
	}
}

func readReloginFile(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("read credential: %v", errRead)
	}
	var got map[string]any
	if errUnmarshal := json.Unmarshal(raw, &got); errUnmarshal != nil {
		t.Fatalf("unmarshal credential: %v", errUnmarshal)
	}
	return got
}

// assertReplaced checks that the credential registered fresh with a clean state
// and did not inherit the old credential's refresh schedule.
func assertReplaced(t *testing.T, manager *coreauth.Manager, before *coreauth.Auth, label string) {
	t.Helper()
	after, ok := manager.GetByID(reloginTestFileName)
	if !ok {
		t.Fatalf("%s: new credential is not registered", label)
	}
	if after.RegistrationEpoch <= before.RegistrationEpoch {
		t.Fatalf("%s: registration epoch = %d, want a fresh registration after %d", label, after.RegistrationEpoch, before.RegistrationEpoch)
	}
	if after.Status != coreauth.StatusActive || after.Unavailable || after.LastError != nil {
		t.Fatalf("%s: state = status %q unavailable %v lastErr %v, want a clean active credential", label, after.Status, after.Unavailable, after.LastError)
	}
	if !after.NextRefreshAfter.IsZero() && !after.NextRefreshAfter.Before(before.NextRefreshAfter) {
		t.Fatalf("%s: next refresh = %v, want the old schedule %v dropped", label, after.NextRefreshAfter, before.NextRefreshAfter)
	}
}

func TestSaveTokenRecord_ReloginReplacesCredential(t *testing.T) {
	for _, failing := range []bool{true, false} {
		label := map[bool]string{true: "failing", false: "healthy"}[failing]
		h, manager, path, before := setupReloginCredential(t, failing)

		if _, errSave := h.saveTokenRecord(context.Background(), newReloginRecord()); errSave != nil {
			t.Fatalf("%s: saveTokenRecord: %v", label, errSave)
		}

		assertReplaced(t, manager, before, label)
		got := readReloginFile(t, path)
		if got["access_token"] != "new-access" || got["refresh_token"] != "new-refresh" {
			t.Fatalf("%s: stored tokens = %v/%v, want the new login", label, got["access_token"], got["refresh_token"])
		}
		if got["note"] != "keep me" {
			t.Fatalf("%s: note = %v, want the user setting carried over", label, got["note"])
		}
	}
}

type failingSaveStore struct{ coreauth.Store }

func (failingSaveStore) Save(context.Context, *coreauth.Auth) (string, error) {
	return "", errors.New("disk full")
}

func (failingSaveStore) Delete(context.Context, string) error {
	return errors.New("delete must not be called")
}

func TestSaveTokenRecord_SaveFailureKeepsOldCredential(t *testing.T) {
	h, manager, path, before := setupReloginCredential(t, true)
	h.tokenStore = failingSaveStore{}

	if _, errSave := h.saveTokenRecord(context.Background(), newReloginRecord()); errSave == nil {
		t.Fatal("saveTokenRecord succeeded, want the store error")
	}

	after, ok := manager.GetByID(reloginTestFileName)
	if !ok {
		t.Fatal("old credential was removed although the new one was not saved")
	}
	if after.RegistrationEpoch != before.RegistrationEpoch {
		t.Fatalf("registration epoch = %d, want the old credential %d untouched", after.RegistrationEpoch, before.RegistrationEpoch)
	}
	if got := readReloginFile(t, path); got["access_token"] != "old-access" {
		t.Fatalf("stored access token = %v, want the old file kept", got["access_token"])
	}
}

func TestWriteAuthFile_UploadReplacesCredential(t *testing.T) {
	for _, failing := range []bool{true, false} {
		label := map[bool]string{true: "failing", false: "healthy"}[failing]
		h, manager, path, before := setupReloginCredential(t, failing)
		data := []byte(`{"type":"claude","email":"user@example.com","access_token":"new-access","refresh_token":"new-refresh"}`)

		if errWrite := h.writeAuthFile(context.Background(), reloginTestFileName, data); errWrite != nil {
			t.Fatalf("%s: writeAuthFile: %v", label, errWrite)
		}

		assertReplaced(t, manager, before, label)
		if got := readReloginFile(t, path); got["access_token"] != "new-access" {
			t.Fatalf("%s: stored access token = %v, want the upload", label, got["access_token"])
		}
	}
}

func TestRemoveReplacedAuths_KeepsPluginVirtualAuths(t *testing.T) {
	authDir := t.TempDir()
	path := filepath.Join(authDir, "plugin-source.json")
	manager := coreauth.NewManager(nil, nil, nil)
	h := NewHandler(&config.Config{AuthDir: authDir}, "", manager)
	virtual := &coreauth.Auth{ID: "plugin-source.json#0", Provider: "plugin", Attributes: map[string]string{"path": path}}
	coreauth.MarkPluginVirtualAuth(virtual, path, 0)
	if _, errRegister := manager.Register(context.Background(), virtual); errRegister != nil {
		t.Fatalf("register virtual auth: %v", errRegister)
	}

	if removed := h.removeReplacedAuths(context.Background(), virtual.ID, path); removed {
		t.Fatal("removeReplacedAuths removed a plugin virtual auth")
	}
	if _, ok := manager.GetByID(virtual.ID); !ok {
		t.Fatal("plugin virtual auth is gone")
	}
}

// reloginPluginAuthProvider owns "custom-plugin" auth files and registers each
// one as a single credential under its own account ID, not the file name.
type reloginPluginAuthProvider struct{ id string }

func (p reloginPluginAuthProvider) Identifier() string { return "custom-plugin" }

func (p reloginPluginAuthProvider) ParseAuth(_ context.Context, req pluginapi.AuthParseRequest) (pluginapi.AuthParseResponse, error) {
	return pluginapi.AuthParseResponse{Handled: true, Auth: pluginapi.AuthData{
		Provider:    "custom-plugin",
		ID:          p.id,
		FileName:    req.FileName,
		Label:       "plugin account",
		StorageJSON: req.RawJSON,
		Metadata:    map[string]any{"type": "custom-plugin"},
	}}, nil
}

func (reloginPluginAuthProvider) StartLogin(context.Context, pluginapi.AuthLoginStartRequest) (pluginapi.AuthLoginStartResponse, error) {
	return pluginapi.AuthLoginStartResponse{}, nil
}

func (reloginPluginAuthProvider) PollLogin(context.Context, pluginapi.AuthLoginPollRequest) (pluginapi.AuthLoginPollResponse, error) {
	return pluginapi.AuthLoginPollResponse{}, nil
}

func (reloginPluginAuthProvider) RefreshAuth(context.Context, pluginapi.AuthRefreshRequest) (pluginapi.AuthRefreshResponse, error) {
	return pluginapi.AuthRefreshResponse{}, nil
}

// A byte-identical re-upload of a plugin-owned file must keep the plugin's
// credential ID registered: the watcher skips the unchanged file, so the upload
// itself has to put the replacement back under that ID.
func TestWriteAuthFile_IdenticalReuploadKeepsPluginCredentialID(t *testing.T) {
	const fileName = "custom-plugin.json"
	const pluginID = "custom-plugin-account-1"
	authDir := t.TempDir()
	path := filepath.Join(authDir, fileName)
	data := []byte(`{"type":"custom-plugin","token":"same"}`)
	if errWrite := os.WriteFile(path, data, 0o600); errWrite != nil {
		t.Fatalf("write plugin credential: %v", errWrite)
	}

	host := pluginhost.New()
	host.RegisterPluginForTest("custom-plugin", pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{AuthProvider: reloginPluginAuthProvider{id: pluginID}},
	})
	manager := coreauth.NewManager(nil, nil, nil)
	h := NewHandler(&config.Config{AuthDir: authDir}, "", manager)
	h.SetPluginHost(host)
	ctx := context.Background()

	// The watcher registered the file under the plugin's ID, and it is failing.
	existing := &coreauth.Auth{
		ID:       pluginID,
		Provider: "custom-plugin",
		FileName: fileName,
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributePath:          path,
			coreauth.AttributeSource:        path,
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
		},
		Metadata: map[string]any{"type": "custom-plugin"},
	}
	if _, errRegister := manager.Register(ctx, existing); errRegister != nil {
		t.Fatalf("register plugin credential: %v", errRegister)
	}
	failing, _ := manager.GetByID(pluginID)
	failing = failing.Clone()
	failing.Status = coreauth.StatusError
	failing.Unavailable = true
	failing.LastError = &coreauth.Error{Code: "unauthorized", Message: "unauthorized", HTTPStatus: 401}
	failing.NextRefreshAfter = time.Now().Add(24 * time.Hour)
	if _, errUpdate := manager.Update(ctx, failing); errUpdate != nil {
		t.Fatalf("update plugin credential: %v", errUpdate)
	}
	before, _ := manager.GetByID(pluginID)

	if errWrite := h.writeAuthFile(ctx, fileName, data); errWrite != nil {
		t.Fatalf("writeAuthFile: %v", errWrite)
	}

	after, ok := manager.GetByID(pluginID)
	if !ok {
		t.Fatalf("plugin credential %q is gone after an identical re-upload", pluginID)
	}
	if after.RegistrationEpoch <= before.RegistrationEpoch {
		t.Fatalf("registration epoch = %d, want a fresh registration after %d", after.RegistrationEpoch, before.RegistrationEpoch)
	}
	if after.Status != coreauth.StatusActive || after.Unavailable || after.LastError != nil {
		t.Fatalf("state = status %q unavailable %v lastErr %v, want a clean active credential", after.Status, after.Unavailable, after.LastError)
	}
	if !after.NextRefreshAfter.IsZero() && !after.NextRefreshAfter.Before(before.NextRefreshAfter) {
		t.Fatalf("next refresh = %v, want the old schedule %v dropped", after.NextRefreshAfter, before.NextRefreshAfter)
	}
	if _, ok := manager.GetByID(fileName); ok {
		t.Fatalf("upload registered the file-name ID %q instead of the plugin ID", fileName)
	}
	atPath := 0
	for _, auth := range manager.List() {
		if auth != nil && sameAuthFilePath(authAttribute(auth, "path"), path) {
			atPath++
		}
	}
	if atPath != 1 {
		t.Fatalf("credentials registered for %s = %d, want exactly the plugin credential", fileName, atPath)
	}
}

// With a relative auth-dir and a plugin host present, a byte-identical re-upload
// of a built-in credential must keep its file-name ID: no plugin handles the
// file, so nothing may treat a path-derived ID difference as plugin ownership.
func TestWriteAuthFile_IdenticalReuploadKeepsBuiltInIDWithRelativeAuthDir(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	const authDir = "auths"
	if errMkdir := os.Mkdir(authDir, 0o700); errMkdir != nil {
		t.Fatalf("create auth dir: %v", errMkdir)
	}
	path := filepath.Join(root, authDir, reloginTestFileName)
	data := []byte(`{"type":"claude","email":"user@example.com","access_token":"same-access","refresh_token":"same-refresh"}`)
	if errWrite := os.WriteFile(path, data, 0o600); errWrite != nil {
		t.Fatalf("write credential: %v", errWrite)
	}

	host := pluginhost.New()
	host.RegisterPluginForTest("custom-plugin", pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{AuthProvider: reloginPluginAuthProvider{id: "custom-plugin-account-1"}},
	})
	manager := coreauth.NewManager(nil, nil, nil)
	h := NewHandler(&config.Config{AuthDir: authDir}, "", manager)
	h.SetPluginHost(host)
	ctx := context.Background()
	if errRegister := h.registerAuthFromFile(ctx, path, nil); errRegister != nil {
		t.Fatalf("register credential: %v", errRegister)
	}
	before, ok := manager.GetByID(reloginTestFileName)
	if !ok {
		t.Fatalf("credential not registered under %q", reloginTestFileName)
	}

	if errWrite := h.writeAuthFile(ctx, reloginTestFileName, data); errWrite != nil {
		t.Fatalf("writeAuthFile: %v", errWrite)
	}

	after, ok := manager.GetByID(reloginTestFileName)
	if !ok {
		t.Fatalf("credential %q is gone after an identical re-upload", reloginTestFileName)
	}
	if after.RegistrationEpoch <= before.RegistrationEpoch {
		t.Fatalf("registration epoch = %d, want a fresh registration after %d", after.RegistrationEpoch, before.RegistrationEpoch)
	}
	atPath := 0
	for _, auth := range manager.List() {
		if auth == nil {
			continue
		}
		if auth.ID == path {
			t.Fatalf("upload registered the absolute path %q as the credential ID", path)
		}
		if sameAuthFilePath(authAttribute(auth, "path"), path) {
			atPath++
		}
	}
	if atPath != 1 {
		t.Fatalf("credentials registered for %s = %d, want exactly one", reloginTestFileName, atPath)
	}
}

// reloginStorageOnlyPluginProvider returns only provider-owned fields in its
// storage, like a plugin that does not round-trip host settings.
type reloginStorageOnlyPluginProvider struct{ reloginPluginAuthProvider }

func (p reloginStorageOnlyPluginProvider) ParseAuth(_ context.Context, req pluginapi.AuthParseRequest) (pluginapi.AuthParseResponse, error) {
	return pluginapi.AuthParseResponse{Handled: true, Auth: pluginapi.AuthData{
		Provider:    "custom-plugin",
		ID:          p.id,
		FileName:    req.FileName,
		StorageJSON: []byte(`{"type":"custom-plugin","token":"same"}`),
		Metadata:    map[string]any{"type": "custom-plugin"},
	}}, nil
}

// The upload already wrote the file as uploaded. Registering the plugin
// replacement must not persist it again from plugin storage, which would drop
// the uploaded host settings and change routing on the next watcher reload.
func TestWriteAuthFile_PluginReplacementKeepsUploadedSettingsOnDisk(t *testing.T) {
	const fileName = "custom-plugin.json"
	const pluginID = "custom-plugin-account-1"
	authDir := t.TempDir()
	path := filepath.Join(authDir, fileName)
	data := []byte(`{"type":"custom-plugin","token":"same","proxy_url":"http://proxy.example:8080","prefix":"team"}`)
	if errWrite := os.WriteFile(path, data, 0o600); errWrite != nil {
		t.Fatalf("write plugin credential: %v", errWrite)
	}

	host := pluginhost.New()
	host.RegisterPluginForTest("custom-plugin", pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{AuthProvider: reloginStorageOnlyPluginProvider{reloginPluginAuthProvider{id: pluginID}}},
	})
	store := sdkAuth.NewFileTokenStore()
	store.SetBaseDir(authDir)
	manager := coreauth.NewManager(store, nil, nil)
	h := NewHandler(&config.Config{AuthDir: authDir}, "", manager)
	h.SetPluginHost(host)
	ctx := context.Background()
	existing := &coreauth.Auth{
		ID:       pluginID,
		Provider: "custom-plugin",
		FileName: fileName,
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributePath:          path,
			coreauth.AttributeSource:        path,
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
		},
		Metadata: map[string]any{"type": "custom-plugin"},
	}
	if _, errRegister := manager.Register(coreauth.WithSkipPersist(ctx), existing); errRegister != nil {
		t.Fatalf("register plugin credential: %v", errRegister)
	}

	if errWrite := h.writeAuthFile(ctx, fileName, data); errWrite != nil {
		t.Fatalf("writeAuthFile: %v", errWrite)
	}

	if _, ok := manager.GetByID(pluginID); !ok {
		t.Fatalf("plugin credential %q is gone after the upload", pluginID)
	}
	onDisk, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("read credential: %v", errRead)
	}
	if string(onDisk) != string(data) {
		t.Fatalf("file on disk = %s, want the uploaded bytes %s", onDisk, data)
	}
	resynthesized := h.pluginReplacementAuth(path, onDisk)
	if resynthesized == nil {
		t.Fatal("re-synthesis of the uploaded file found no plugin credential")
	}
	if resynthesized.ProxyURL != "http://proxy.example:8080" || resynthesized.Prefix != "team" {
		t.Fatalf("re-synthesized proxy %q prefix %q, want the uploaded settings", resynthesized.ProxyURL, resynthesized.Prefix)
	}
}
