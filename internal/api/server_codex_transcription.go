package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"path/filepath"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

const (
	// codexTranscribeURL is the ChatGPT dictation endpoint the Codex CLI uses.
	codexTranscribeURL = "https://chatgpt.com/backend-api/transcribe"
	// maxTranscriptionAudio matches the OpenAI audio API file limit.
	maxTranscriptionAudio    = 25 << 20
	maxTranscriptionField    = 4 << 10
	maxTranscriptionResponse = 1 << 20
)

// transcriptionFormats maps accepted media types and file extensions onto the
// formats the dictation endpoint accepts: wav, mp3, m4a, webm and ogg.
var transcriptionFormats = map[string]string{
	"audio/wav": "wav", "audio/x-wav": "wav", "audio/wave": "wav", "audio/vnd.wave": "wav", ".wav": "wav",
	"audio/mpeg": "mp3", "audio/mp3": "mp3", "audio/mpga": "mp3", ".mp3": "mp3", ".mpga": "mp3", ".mpeg": "mp3",
	"audio/mp4": "m4a", "audio/m4a": "m4a", "audio/x-m4a": "m4a", ".m4a": "m4a", ".mp4": "m4a",
	"audio/webm": "webm", "video/webm": "webm", ".webm": "webm",
	"audio/ogg": "ogg", "audio/opus": "ogg", "application/ogg": "ogg", ".ogg": "ogg", ".oga": "ogg", ".opus": "ogg",
}

var transcriptionMediaTypes = map[string]string{
	"wav": "audio/wav", "mp3": "audio/mpeg", "m4a": "audio/mp4", "webm": "audio/webm", "ogg": "audio/ogg",
}

type transcriptionUpload struct {
	audio          []byte
	format         string
	responseFormat string
	model          string
}

// codexAudioTranscriptions serves the OpenAI-compatible POST /v1/audio/transcriptions
// through the ChatGPT dictation endpoint of a Codex OAuth account. The finished
// transcript is returned at once; streaming, timestamps and prompts are not supported.
func (s *Server) codexAudioTranscriptions(c *gin.Context) {
	if s == nil || s.handlers == nil || s.handlers.AuthManager == nil {
		writeTranscriptionError(c, http.StatusServiceUnavailable, "Codex auth manager unavailable", "server_error")
		return
	}
	manager := s.handlers.AuthManager
	if manager.HomeEnabled() {
		writeTranscriptionError(c, http.StatusNotImplemented, "Audio transcription is not available while CLIProxyAPIHome dispatch is enabled", "not_supported_error")
		return
	}
	upload, status, errUpload := readTranscriptionUpload(c)
	if errUpload != nil {
		writeTranscriptionError(c, status, errUpload.Error(), "invalid_request_error")
		return
	}

	// No client headers reach selection: dictation is self-contained and must not
	// inherit a conversation's account binding.
	ctx := context.WithValue(c.Request.Context(), "gin", c)
	selected, errSelect := manager.SelectAuthByKind(ctx, "codex", "", auth.AuthKindOAuth, coreexecutor.Options{})
	if errSelect != nil || selected == nil {
		if errSelect == nil {
			errSelect = errors.New("Codex auth unavailable")
		}
		for _, value := range auth.SafeResponseHeaders(errSelect).Values("Retry-After") {
			c.Writer.Header().Add("Retry-After", value)
		}
		writeTranscriptionError(c, clienterror.HTTPStatusFromErrorOr(errSelect, http.StatusServiceUnavailable), "No Codex account is available for transcription", "server_error")
		return
	}
	logging.SetGinCPATraceID(c, selected.EnsureIndex())

	body, contentType, errBody := transcriptionUpstreamBody(upload)
	if errBody != nil {
		writeTranscriptionError(c, http.StatusInternalServerError, "Failed to build the transcription request", "server_error")
		return
	}
	userAgent, originator := executor.CodexClientIdentity()
	headers := make(http.Header)
	headers.Set("Content-Type", contentType)
	headers.Set("Accept", "application/json")
	headers.Set("User-Agent", userAgent)
	headers.Set("Originator", originator)
	if accountID, ok := selected.Metadata["account_id"].(string); ok && strings.TrimSpace(accountID) != "" {
		headers.Set("Chatgpt-Account-Id", accountID)
	}
	req, errRequest := manager.NewHttpRequest(ctx, selected, http.MethodPost, codexTranscribeURL, body, headers)
	if errRequest != nil {
		// Credential problems belong to the Codex account, not the client: report 502.
		log.WithError(errRequest).Warn("codex transcription: prepare upstream request failed")
		writeTranscriptionError(c, http.StatusBadGateway, "Failed to prepare the transcription request", "server_error")
		return
	}
	cfg := s.getConfig()
	authType, authValue := selected.AccountInfo()
	helps.RecordAPIRequest(ctx, cfg, helps.UpstreamRequestLog{
		URL:       codexTranscribeURL,
		Method:    http.MethodPost,
		Headers:   req.Header.Clone(),
		Body:      []byte(fmt.Sprintf("<%s audio, %d bytes>", upload.format, len(upload.audio))),
		Provider:  "codex",
		AuthID:    selected.ID,
		AuthLabel: selected.Label,
		AuthType:  authType,
		AuthValue: authValue,
	})
	resp, errDo := manager.HttpRequest(ctx, selected, req)
	if errDo != nil {
		helps.RecordAPIResponseError(ctx, cfg, errDo)
		log.WithError(errDo).Warn("codex transcription: upstream request failed")
		writeTranscriptionError(c, http.StatusBadGateway, "Transcription request failed upstream", "api_error")
		return
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("codex transcription: close response body error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, cfg, resp.StatusCode, resp.Header.Clone())
	upstreamBody, errRead := io.ReadAll(io.LimitReader(resp.Body, maxTranscriptionResponse))
	helps.AppendAPIResponseChunk(ctx, cfg, upstreamBody)
	if errRead != nil {
		helps.RecordAPIResponseError(ctx, cfg, errRead)
		writeTranscriptionError(c, http.StatusBadGateway, "Failed to read the transcription response", "api_error")
		return
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		log.WithField("status", resp.StatusCode).Warnf("codex transcription upstream rejected the request: %s", logging.SafeDiagnosticForLog(string(upstreamBody)))
		status, message := transcriptionUpstreamError(resp.StatusCode, upstreamBody)
		if status == http.StatusTooManyRequests {
			if retryAfter := strings.TrimSpace(resp.Header.Get("Retry-After")); retryAfter != "" {
				c.Header("Retry-After", retryAfter)
			}
		}
		writeTranscriptionError(c, status, message, "api_error")
		return
	}
	var transcript struct {
		Text *string `json:"text"`
	}
	if errDecode := json.Unmarshal(upstreamBody, &transcript); errDecode != nil || transcript.Text == nil {
		log.Warnf("codex transcription: unexpected upstream response: %s", logging.SafeDiagnosticForLog(string(upstreamBody)))
		writeTranscriptionError(c, http.StatusBadGateway, "Unexpected transcription response from upstream", "api_error")
		return
	}
	if upload.responseFormat == "text" {
		c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(*transcript.Text))
		return
	}
	c.JSON(http.StatusOK, gin.H{"text": *transcript.Text})
}

// readTranscriptionUpload reads the multipart form of an OpenAI transcription request.
func readTranscriptionUpload(c *gin.Context) (*transcriptionUpload, int, error) {
	mediaType, _, errType := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if errType != nil || !strings.EqualFold(mediaType, "multipart/form-data") {
		return nil, http.StatusBadRequest, errors.New("Content-Type must be multipart/form-data with a file field")
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxTranscriptionAudio+1<<20)
	reader, errReader := c.Request.MultipartReader()
	if errReader != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("Invalid multipart body: %v", errReader)
	}
	upload := &transcriptionUpload{}
	var fileType, fileName string
	for {
		part, errPart := reader.NextPart()
		if errors.Is(errPart, io.EOF) {
			break
		}
		if errPart != nil {
			return nil, transcriptionReadStatus(errPart), fmt.Errorf("Invalid multipart body: %v", errPart)
		}
		name := part.FormName()
		if name == "file" {
			audio, errAudio := io.ReadAll(io.LimitReader(part, maxTranscriptionAudio+1))
			if errAudio != nil {
				return nil, transcriptionReadStatus(errAudio), fmt.Errorf("Failed to read the audio file: %v", errAudio)
			}
			if len(audio) > maxTranscriptionAudio {
				return nil, http.StatusRequestEntityTooLarge, errors.New("Audio file is larger than 25 MB")
			}
			upload.audio = audio
			fileType = part.Header.Get("Content-Type")
			fileName = part.FileName()
			continue
		}
		if name != "response_format" && name != "model" && name != "stream" {
			// Accepted but unused fields (prompt, language, temperature, ...) are discarded.
			if _, errDiscard := io.Copy(io.Discard, part); errDiscard != nil {
				return nil, transcriptionReadStatus(errDiscard), fmt.Errorf("Invalid multipart body: %v", errDiscard)
			}
			continue
		}
		value, errValue := io.ReadAll(io.LimitReader(part, maxTranscriptionField+1))
		if errValue != nil {
			return nil, transcriptionReadStatus(errValue), fmt.Errorf("Invalid multipart body: %v", errValue)
		}
		if len(value) > maxTranscriptionField {
			return nil, http.StatusBadRequest, fmt.Errorf("Form field %q is too long", name)
		}
		text := strings.ToLower(strings.TrimSpace(string(value)))
		switch name {
		case "response_format":
			upload.responseFormat = text
		case "model":
			upload.model = strings.TrimSpace(string(value))
		case "stream":
			if text == "true" || text == "1" {
				return nil, http.StatusBadRequest, errors.New("Streaming transcription is not supported; omit stream to receive the finished transcript")
			}
		}
	}
	if len(upload.audio) == 0 {
		return nil, http.StatusBadRequest, errors.New("The file field with the audio recording is required")
	}
	switch upload.responseFormat {
	case "":
		upload.responseFormat = "json"
	case "json", "text":
	default:
		return nil, http.StatusBadRequest, fmt.Errorf("response_format %q is not supported; use json or text", upload.responseFormat)
	}
	upload.format = transcriptionFormat(fileType, fileName)
	if upload.format == "" {
		return nil, http.StatusBadRequest, errors.New("Unsupported audio format; use wav, mp3, m4a, webm or ogg")
	}
	return upload, http.StatusOK, nil
}

func transcriptionReadStatus(err error) int {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return http.StatusRequestEntityTooLarge
	}
	return clienterror.HTTPStatusFromErrorOr(err, http.StatusBadRequest)
}

// transcriptionFormat prefers the part's media type and falls back to the file extension.
func transcriptionFormat(contentType, fileName string) string {
	if mediaType, _, errType := mime.ParseMediaType(contentType); errType == nil {
		if format := transcriptionFormats[strings.ToLower(mediaType)]; format != "" {
			return format
		}
	}
	return transcriptionFormats[strings.ToLower(filepath.Ext(fileName))]
}

func transcriptionUpstreamBody(upload *transcriptionUpload) ([]byte, string, error) {
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="audio.%s"`, upload.format))
	header.Set("Content-Type", transcriptionMediaTypes[upload.format])
	part, errPart := writer.CreatePart(header)
	if errPart != nil {
		return nil, "", errPart
	}
	if _, errWrite := part.Write(upload.audio); errWrite != nil {
		return nil, "", errWrite
	}
	if errClose := writer.Close(); errClose != nil {
		return nil, "", errClose
	}
	return buffer.Bytes(), writer.FormDataContentType(), nil
}

// transcriptionUpstreamError maps a rejected dictation call onto a client status.
// Request problems keep their status; account problems become 502 because the
// client's own credentials were fine.
func transcriptionUpstreamError(status int, body []byte) (int, string) {
	detail := ""
	var parsed struct {
		Detail any `json:"detail"`
		Error  struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &parsed) == nil {
		switch value := parsed.Detail.(type) {
		case string:
			detail = value
		case map[string]any:
			detail, _ = value["message"].(string)
		}
		if detail == "" {
			detail = parsed.Error.Message
		}
	}
	if runes := []rune(detail); len(runes) > 300 {
		detail = string(runes[:300])
	}
	message := fmt.Sprintf("Transcription failed upstream (HTTP %d)", status)
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity, http.StatusTooManyRequests:
		if detail = strings.TrimSpace(detail); detail != "" {
			message += ": " + detail
		}
		return status, message
	}
	// Account-side details stay in the server log.
	return http.StatusBadGateway, message
}

func writeTranscriptionError(c *gin.Context, status int, message, errorType string) {
	c.JSON(status, gin.H{"error": gin.H{"message": message, "type": errorType}})
}
