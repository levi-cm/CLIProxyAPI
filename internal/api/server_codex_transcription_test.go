package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type capturedTranscription struct {
	url, authorization, account, userAgent string
	fileName, fileType                     string
	audio                                  []byte
	otherParts                             []string
}

type transcriptionUpstream struct {
	status  int
	header  http.Header
	body    string
	calls   int
	request capturedTranscription
}

func newTranscriptionServer(t *testing.T, siwc bool, upstream *transcriptionUpstream) (*Server, context.Context) {
	t.Helper()
	return setupTranscriptionServer(t, newTestServer(t), siwc, upstream)
}

func setupTranscriptionServer(t *testing.T, server *Server, siwc bool, upstream *transcriptionUpstream) (*Server, context.Context) {
	t.Helper()
	server.handlers.AuthManager.RegisterExecutor(executor.NewCodexAutoExecutor(server.getConfig()))
	metadata := map[string]any{
		"type":          "codex",
		"access_token":  "original-oauth-token",
		"refresh_token": "original-refresh-token",
		"account_id":    "original-account",
	}
	if siwc {
		metadata["use_siwc"] = true
		metadata["siwc"] = map[string]any{
			"access_token":  "nested-siwc-token",
			"refresh_token": "nested-siwc-refresh-token",
			"client_id":     "oaiapp_test",
		}
	}
	credential := &auth.Auth{ID: "codex-transcription", Provider: "codex", Status: auth.StatusActive, Metadata: metadata}
	registry.GetGlobalRegistry().RegisterClient(credential.ID, "codex", []*registry.ModelInfo{{ID: "gpt-6.1-sol"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(credential.ID) })
	if _, errRegister := server.handlers.AuthManager.Register(t.Context(), credential); errRegister != nil {
		t.Fatalf("register Codex credential: %v", errRegister)
	}
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", codexSearchSIWCTransport(func(req *http.Request) (*http.Response, error) {
		upstream.calls++
		upstream.request = captureTranscriptionRequest(t, req)
		header := upstream.header
		if header == nil {
			header = http.Header{"Content-Type": {"application/json"}}
		}
		return &http.Response{StatusCode: upstream.status, Header: header, Body: io.NopCloser(strings.NewReader(upstream.body)), Request: req}, nil
	}))
	return server, ctx
}

func captureTranscriptionRequest(t *testing.T, req *http.Request) capturedTranscription {
	t.Helper()
	captured := capturedTranscription{
		url:           req.URL.String(),
		authorization: req.Header.Get("Authorization"),
		account:       req.Header.Get("Chatgpt-Account-Id"),
		userAgent:     req.Header.Get("User-Agent"),
	}
	_, params, errType := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if errType != nil {
		t.Fatalf("upstream Content-Type: %v", errType)
	}
	reader := multipart.NewReader(req.Body, params["boundary"])
	for {
		part, errPart := reader.NextPart()
		if errPart == io.EOF {
			break
		}
		if errPart != nil {
			t.Fatalf("upstream multipart: %v", errPart)
		}
		data, _ := io.ReadAll(part)
		if part.FormName() != "file" {
			captured.otherParts = append(captured.otherParts, part.FormName())
			continue
		}
		captured.fileName = part.FileName()
		captured.fileType = part.Header.Get("Content-Type")
		captured.audio = data
	}
	return captured
}

type transcriptionPart struct {
	name, fileName, contentType string
	data                        []byte
}

func transcriptionRequest(t *testing.T, ctx context.Context, parts ...transcriptionPart) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, part := range parts {
		header := make(textproto.MIMEHeader)
		disposition := `form-data; name="` + part.name + `"`
		if part.fileName != "" {
			disposition += `; filename="` + part.fileName + `"`
		}
		header.Set("Content-Disposition", disposition)
		if part.contentType != "" {
			header.Set("Content-Type", part.contentType)
		}
		field, errCreate := writer.CreatePart(header)
		if errCreate != nil {
			t.Fatalf("create part: %v", errCreate)
		}
		_, _ = field.Write(part.data)
	}
	if errClose := writer.Close(); errClose != nil {
		t.Fatalf("close multipart: %v", errClose)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &body).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}

func TestCodexAudioTranscriptionsForwardsToDictation(t *testing.T) {
	audio := []byte("RIFF\x00\x01\x02 fake wav \xff\xfe audio")
	for _, testCase := range []struct {
		name         string
		siwc         bool
		file         transcriptionPart
		extra        []transcriptionPart
		wantFileName string
		wantFileType string
		wantType     string
		wantBody     string
	}{
		{
			name: "json_default",
			file: transcriptionPart{name: "file", fileName: "dictation.wav", contentType: "audio/wav", data: audio},
			extra: []transcriptionPart{
				{name: "model", data: []byte("gpt-transcribe")},
				{name: "languages[]", data: []byte("de")},
				{name: "prompt", data: bytes.Repeat([]byte("vocabulary "), 500)},
				{name: "stream", data: []byte("false")},
			},
			wantFileName: "audio.wav",
			wantFileType: "audio/wav",
			wantType:     "application/json",
			wantBody:     `{"text":"hello world"}`,
		},
		{
			name:         "text_format_extension_fallback",
			file:         transcriptionPart{name: "file", fileName: "clip.webm", contentType: "application/octet-stream", data: audio},
			extra:        []transcriptionPart{{name: "model", data: []byte("whisper-1")}, {name: "response_format", data: []byte("text")}},
			wantFileName: "audio.webm",
			wantFileType: "audio/webm",
			wantType:     "text/plain",
			wantBody:     "hello world",
		},
		{
			// The dictation endpoint rejects SIWC tokens; the Codex User-Agent keeps the original OAuth token.
			name:         "siwc_uses_original_oauth",
			siwc:         true,
			file:         transcriptionPart{name: "file", fileName: "note.mp3", contentType: "audio/mpeg", data: audio},
			wantFileName: "audio.mp3",
			wantFileType: "audio/mpeg",
			wantType:     "application/json",
			wantBody:     `{"text":"hello world"}`,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			upstream := &transcriptionUpstream{status: http.StatusOK, body: `{"text":"hello world","asset_pointer":"sediment://file_x","asset_ttl":"30d","asset_format":"wav"}`}
			server, ctx := newTranscriptionServer(t, testCase.siwc, upstream)
			recorder := httptest.NewRecorder()
			server.engine.ServeHTTP(recorder, transcriptionRequest(t, ctx, append(testCase.extra, testCase.file)...))

			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
			}
			if got := recorder.Body.String(); got != testCase.wantBody {
				t.Errorf("body = %q, want %q", got, testCase.wantBody)
			}
			if got := recorder.Header().Get("Content-Type"); !strings.HasPrefix(got, testCase.wantType) {
				t.Errorf("Content-Type = %q, want %s", got, testCase.wantType)
			}
			if upstream.calls != 1 {
				t.Fatalf("upstream calls = %d, want 1", upstream.calls)
			}
			got := upstream.request
			if got.url != "https://chatgpt.com/backend-api/transcribe" {
				t.Errorf("upstream URL = %q", got.url)
			}
			if got.authorization != "Bearer original-oauth-token" {
				t.Errorf("upstream Authorization = %q, want the original OAuth token", got.authorization)
			}
			if got.account != "original-account" {
				t.Errorf("upstream Chatgpt-Account-Id = %q", got.account)
			}
			if wantUA, _ := executor.CodexClientIdentity(); got.userAgent != wantUA {
				t.Errorf("upstream User-Agent = %q, want %q", got.userAgent, wantUA)
			}
			if got.fileName != testCase.wantFileName || got.fileType != testCase.wantFileType {
				t.Errorf("upstream file = %q (%s), want %q (%s)", got.fileName, got.fileType, testCase.wantFileName, testCase.wantFileType)
			}
			if !bytes.Equal(got.audio, audio) {
				t.Errorf("upstream audio differs from the upload")
			}
			if len(got.otherParts) != 0 {
				t.Errorf("upstream received extra form fields %v", got.otherParts)
			}
		})
	}
}

func TestCodexAudioTranscriptionsRejectsBadInput(t *testing.T) {
	audio := []byte("fake audio")
	for _, testCase := range []struct {
		name       string
		parts      []transcriptionPart
		rawJSON    bool
		wantStatus int
	}{
		{name: "missing_file", parts: []transcriptionPart{{name: "model", data: []byte("whisper-1")}}, wantStatus: http.StatusBadRequest},
		{name: "empty_file", parts: []transcriptionPart{{name: "file", fileName: "a.wav", contentType: "audio/wav"}}, wantStatus: http.StatusBadRequest},
		{name: "unsupported_format", parts: []transcriptionPart{{name: "file", fileName: "a.flac", contentType: "audio/flac", data: audio}}, wantStatus: http.StatusBadRequest},
		{name: "unsupported_response_format", parts: []transcriptionPart{{name: "file", fileName: "a.wav", contentType: "audio/wav", data: audio}, {name: "response_format", data: []byte("srt")}}, wantStatus: http.StatusBadRequest},
		{name: "streaming_requested", parts: []transcriptionPart{{name: "stream", data: []byte("true")}, {name: "file", fileName: "a.wav", contentType: "audio/wav", data: audio}}, wantStatus: http.StatusBadRequest},
		{name: "too_large", parts: []transcriptionPart{{name: "file", fileName: "a.wav", contentType: "audio/wav", data: make([]byte, maxTranscriptionAudio+1)}}, wantStatus: http.StatusRequestEntityTooLarge},
		{name: "not_multipart", rawJSON: true, wantStatus: http.StatusBadRequest},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			upstream := &transcriptionUpstream{status: http.StatusOK, body: `{"text":"unused"}`}
			server, ctx := newTranscriptionServer(t, false, upstream)
			req := transcriptionRequest(t, ctx, testCase.parts...)
			if testCase.rawJSON {
				req = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", strings.NewReader(`{"file":"x"}`)).WithContext(ctx)
				req.Header.Set("Authorization", "Bearer test-key")
				req.Header.Set("Content-Type", "application/json")
			}
			recorder := httptest.NewRecorder()
			server.engine.ServeHTTP(recorder, req)
			if recorder.Code != testCase.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", recorder.Code, testCase.wantStatus, recorder.Body.String())
			}
			var payload struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if errDecode := json.Unmarshal(recorder.Body.Bytes(), &payload); errDecode != nil || payload.Error.Message == "" {
				t.Errorf("error body = %s, want an OpenAI-style error", recorder.Body.String())
			}
			if upstream.calls != 0 {
				t.Errorf("upstream calls = %d, want 0", upstream.calls)
			}
		})
	}
}

func TestCodexAudioTranscriptionsMapsUpstreamErrors(t *testing.T) {
	for _, testCase := range []struct {
		name           string
		status         int
		header         http.Header
		body           string
		wantStatus     int
		wantRetryAfter string
		wantMessage    string
		hiddenDetail   string
	}{
		{name: "rate_limited", status: http.StatusTooManyRequests, header: http.Header{"Retry-After": {"30"}}, body: `{"detail":"Too many requests"}`, wantStatus: http.StatusTooManyRequests, wantRetryAfter: "30", wantMessage: "Too many requests"},
		{name: "bad_audio", status: http.StatusBadRequest, body: `{"detail":{"message":"Audio could not be decoded"}}`, wantStatus: http.StatusBadRequest, wantMessage: "Audio could not be decoded"},
		{name: "account_rejected", status: http.StatusUnauthorized, body: `{"detail":"workspace deactivated"}`, wantStatus: http.StatusBadGateway, wantMessage: "HTTP 401", hiddenDetail: "workspace deactivated"},
		{name: "server_error", status: http.StatusInternalServerError, body: `oops`, wantStatus: http.StatusBadGateway, wantMessage: "HTTP 500"},
		{name: "unexpected_success_body", status: http.StatusOK, body: `<html>`, wantStatus: http.StatusBadGateway, wantMessage: "Unexpected transcription response"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			upstream := &transcriptionUpstream{status: testCase.status, header: testCase.header, body: testCase.body}
			server, ctx := newTranscriptionServer(t, false, upstream)
			recorder := httptest.NewRecorder()
			server.engine.ServeHTTP(recorder, transcriptionRequest(t, ctx, transcriptionPart{name: "file", fileName: "a.wav", contentType: "audio/wav", data: []byte("audio")}))
			if recorder.Code != testCase.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", recorder.Code, testCase.wantStatus, recorder.Body.String())
			}
			if got := recorder.Header().Get("Retry-After"); got != testCase.wantRetryAfter {
				t.Errorf("Retry-After = %q, want %q", got, testCase.wantRetryAfter)
			}
			if !strings.Contains(recorder.Body.String(), testCase.wantMessage) {
				t.Errorf("body = %s, want it to mention %q", recorder.Body.String(), testCase.wantMessage)
			}
			if testCase.hiddenDetail != "" && strings.Contains(recorder.Body.String(), testCase.hiddenDetail) {
				t.Errorf("body = %s, must not pass the account-side detail to the client", recorder.Body.String())
			}
		})
	}
}

func TestCodexAudioTranscriptionsKeepsAudioOutOfRequestLogs(t *testing.T) {
	logsDir := t.TempDir()
	cfg := parseTestServerConfigYAML(t, "config-version: 8\naccess:\n  api-keys:\n    - test-key\nobservability:\n  logs:\n    request-log: true\n")
	server := newTestServerWithConfig(t, cfg, WithRequestLoggerFactory(func(c *config.Config, configPath string) logging.RequestLogger {
		return logging.NewFileRequestLogger(c.RequestLog, logsDir, filepath.Dir(configPath), c.ErrorLogsMaxFiles)
	}))
	upstream := &transcriptionUpstream{status: http.StatusOK, body: `{"text":"hello world"}`}
	server, ctx := setupTranscriptionServer(t, server, false, upstream)
	marker := []byte("VOICE-RECORDING-MARKER-7f3a")
	recorder := httptest.NewRecorder()
	server.engine.ServeHTTP(recorder, transcriptionRequest(t, ctx, transcriptionPart{name: "file", fileName: "a.wav", contentType: "audio/wav", data: append(marker, make([]byte, 4096)...)}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
	}
	if upstream.calls != 1 || !bytes.HasPrefix(upstream.request.audio, marker) {
		t.Fatalf("upstream did not receive the audio (calls=%d)", upstream.calls)
	}
	logFiles := 0
	errWalk := filepath.WalkDir(logsDir, func(path string, entry fs.DirEntry, errEntry error) error {
		if errEntry != nil || entry.IsDir() {
			return errEntry
		}
		logFiles++
		data, errRead := os.ReadFile(path)
		if errRead != nil {
			return errRead
		}
		if bytes.Contains(data, marker) {
			t.Errorf("request log %s contains the uploaded audio", filepath.Base(path))
		}
		return nil
	})
	if errWalk != nil {
		t.Fatalf("walk request logs: %v", errWalk)
	}
	if logFiles == 0 {
		t.Fatal("no request log was written; the test would not detect leaked audio")
	}
}

func TestRootEndpointListsAudioTranscriptions(t *testing.T) {
	server := newTestServer(t)
	recorder := httptest.NewRecorder()
	server.engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(recorder.Body.String(), "POST /v1/audio/transcriptions") {
		t.Fatalf("root endpoint list = %s, want POST /v1/audio/transcriptions", recorder.Body.String())
	}
}
