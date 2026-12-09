package status

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/authority"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/handover"
)

func New(tokenFile string, agent *authority.Agent, handovers *handover.Manager, gatewayCounters func() map[string]int64) (http.Handler, error) {
	token, err := readToken(tokenFile)
	if err != nil {
		return nil, err
	}
	expected := sha256.Sum256([]byte(token))
	auth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/healthz" {
				next.ServeHTTP(w, r)
				return
			}
			header := r.Header.Values("Authorization")
			var scheme, value string
			if len(header) == 1 {
				scheme, value, _ = strings.Cut(header[0], " ")
			}
			actual := sha256.Sum256([]byte(value))
			if subtle.ConstantTimeCompare(actual[:], expected[:]) != 1 || !strings.EqualFold(scheme, "Bearer") {
				w.Header().Set("WWW-Authenticate", "Bearer")
				write(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
		write(w, http.StatusOK, struct {
			authority.Status
			Gateway map[string]int64 `json:"gateway_counters"`
		}{agent.Status(), gatewayCounters()})
	})
	mux.HandleFunc("POST /v1/retire", func(w http.ResponseWriter, r *http.Request) {
		// The retire command reports how its handover ended. Its own output stays
		// in the preStop hook, so this puts the outcome in the agent log.
		slog.Info("retire_received", "handover", reportedHandover(r.URL.Query().Get("handover")))
		if errRetire := agent.Retire(r.Context()); errRetire != nil {
			write(w, http.StatusServiceUnavailable, map[string]string{"error": "retire_unconfirmed"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /v1/handover", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			To string `json:"to"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil || decoder.Decode(new(any)) != io.EOF {
			write(w, http.StatusBadRequest, map[string]string{"error": "invalid_body"})
			return
		}
		id, err := handovers.Start(body.To)
		switch {
		case errors.Is(err, handover.ErrInvalidTarget):
			write(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		case errors.Is(err, handover.ErrBusy), errors.Is(err, handover.ErrNotWriter):
			write(w, http.StatusConflict, map[string]string{"error": err.Error()})
		case err != nil:
			write(w, http.StatusInternalServerError, map[string]string{"error": "handover_failed"})
		default:
			write(w, http.StatusAccepted, map[string]string{"attempt_id": id})
		}
	})
	mux.HandleFunc("GET /v1/handover/{id}", func(w http.ResponseWriter, r *http.Request) {
		result, ok := handovers.Get(r.PathValue("id"))
		if !ok {
			write(w, http.StatusNotFound, map[string]string{"error": "attempt_not_found"})
			return
		}
		write(w, http.StatusOK, result)
	})
	return auth(mux), nil
}

func write(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(value)
}

func readToken(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read admin token file: %w", err)
	}
	token := strings.TrimRight(string(raw), "\r\n")
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", errors.New("admin token must be a non-empty bearer token")
	}
	return token, nil
}
