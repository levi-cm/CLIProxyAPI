package api

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/httpwire"
	log "github.com/sirupsen/logrus"
)

// Fork-owned HA wiring for the HTTP server (two-site failover, Gate H and probes).
// Every entry point is a no-op unless HA mode is on (ha.Default() != nil).

// haExemptPaths bypass Gate H: probes and the static control panel page.
var haExemptPaths = map[string]bool{
	"/healthz":         true,
	"/livez":           true,
	"/startupz":        true,
	"/readyz":          true,
	"/ready-k8s":       true,
	"/management.html": true,
}

// haManagementPrefixes are the management API trees checked against the refused list.
var haManagementPrefixes = []string{"/v0/management/", "/v8/management/"}

// haRefusedManagementPosts are POST routes refused on every node in HA mode
// (spec §6.3): plugin installs, credential uploads and imports outside the
// decorated store, and the general API-call relay, which can call token
// issuers outside the auth manager.
var haRefusedManagementPosts = map[string]bool{
	"/v0/management/plugin-store/:id/install":  true,
	"/v0/management/api-call":                  true,
	"/v0/management/auth-files":                true,
	"/v0/management/vertex/import":             true,
	"/v8/management/plugins/store/:id/install": true,
	"/v8/management/requests/api-call":         true,
	"/v8/management/credentials":               true,
	"/v8/management/oauth/import":              true,
	"/v8/management/oauth/siwc/bind":           true,
	"/v8/management/oauth/callback":            true,
}

// haAllowedManagementWrites are PUT/PATCH/DELETE routes that stay allowed: they
// change logs, OAuth sessions or runtime quota state, not config or credential
// files. Every other management PUT/PATCH/DELETE (config writes, API keys, raw
// YAML, plugin removal and config, credential deletes, status and field edits)
// is refused, so a new upstream config route is refused by default.
var haAllowedManagementWrites = map[string]bool{
	"DELETE /v0/management/logs":               true,
	"DELETE /v0/management/oauth-session":      true,
	"DELETE /v0/management/plugins/:id/quota":  true,
	"DELETE /v8/management/observability/logs": true,
	"DELETE /v8/management/oauth/session":      true,
	"DELETE /v8/management/plugins/:id/quota":  true,
	// Account-policy runtime state belongs to Gate P (Increment 2), not to Gate H.
	"DELETE /v8/management/account-policy/resets/schedule/:schedule_id": true,
	"PUT /v8/management/account-policy/routing-override":                true,
	"DELETE /v8/management/account-policy/routing-override":             true,
}

// haRefusedManagementRoute reports whether a registered route (gin FullPath)
// is a state-changing management route refused in HA mode.
func haRefusedManagementRoute(method, fullPath string) bool {
	managed := false
	for _, prefix := range haManagementPrefixes {
		if strings.HasPrefix(fullPath, prefix) {
			managed = true
			break
		}
	}
	if !managed {
		return false
	}
	switch method {
	case http.MethodGet:
		// These login initiators and the SIWC callback can launch a
		// credential write that outlives the HTTP request.
		return fullPath == "/v8/management/oauth/auth-url" || fullPath == "/v8/management/oauth/callback" ||
			(strings.HasPrefix(fullPath, "/v0/management/") && strings.HasSuffix(fullPath, "-auth-url"))
	case http.MethodPost:
		return haRefusedManagementPosts[fullPath]
	case http.MethodPut, http.MethodPatch, http.MethodDelete:
		return !haAllowedManagementWrites[method+" "+fullPath]
	default:
		return false
	}
}

// haGateMiddlewares returns Gate H when HA mode is on and nil otherwise, so
// engine.Use installs nothing when HA mode is off.
func (s *Server) haGateMiddlewares() []gin.HandlerFunc {
	client := ha.Default()
	if client == nil {
		return nil
	}
	log.WithField("mode", client.Mode()).Info("ha: Gate H installed")
	return []gin.HandlerFunc{haGateMiddleware(client)}
}

// haGateMiddleware is Gate H: admission, refused management routes, fence
// cancellation of admitted requests and hijacked connections.
func haGateMiddleware(client *ha.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c == nil || c.Request == nil || c.Request.URL == nil {
			return
		}
		if haExemptPaths[c.Request.URL.Path] {
			c.Next()
			return
		}
		if haRefusedManagementRoute(c.Request.Method, c.FullPath()) {
			if !client.Observe() {
				closeUnconsumedRequestOnAbort(c)
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "refused_in_ha_mode"})
				return
			}
			client.ObserveLog("ha observe: would refuse management route", log.Fields{"method": c.Request.Method, "route": c.FullPath()})
		}
		admission, errAdmit := client.Admit(c.Request.Context())
		if errAdmit != nil {
			reason := "not_writer"
			if errors.Is(errAdmit, ha.ErrAdmissionClosed) {
				reason = "admission_closed"
			}
			haRefuse(c, reason)
			return
		}
		defer admission.Done()
		c.Request = c.Request.WithContext(admission.Context())
		c.Writer = &haResponseWriter{ResponseWriter: c.Writer, admission: admission}
		c.Next()
	}
}

// haRefuse answers 503 with the not-admitted marker: nothing reached a provider.
func haRefuse(c *gin.Context, reason string) {
	closeUnconsumedRequestOnAbort(c)
	c.Header("Retry-After", "1")
	c.Header(ha.NotAdmittedHeader, "1")
	c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "not_admitted", "reason": reason})
}

// haResponseWriter strips the not-admitted marker from admitted responses and
// the egress refusal tag from all responses, and registers hijacked
// connections with the admission.
type haResponseWriter struct {
	gin.ResponseWriter
	admission   *ha.Admission
	notAdmitted bool
}

func (w *haResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *haResponseWriter) stripMarker() {
	// The egress gateway's refusal tag is internal to this node.
	w.ResponseWriter.Header().Del(ha.EgressRefusedHeader)
	if !w.notAdmitted {
		w.ResponseWriter.Header().Del(ha.NotAdmittedHeader)
	}
}

// WriteHeader turns an error answer into the not-admitted 503 when the egress
// gateway refused every upstream attempt: no provider saw the request, so the
// client may replay it at the other site.
func (w *haResponseWriter) WriteHeader(code int) {
	if code >= http.StatusBadRequest && !w.Written() && w.admission.NotAdmitted() {
		w.notAdmitted = true
		w.ResponseWriter.Header().Set("Retry-After", "1")
		w.ResponseWriter.Header().Set(ha.NotAdmittedHeader, "1")
		code = http.StatusServiceUnavailable
	}
	w.stripMarker()
	w.ResponseWriter.WriteHeader(code)
}

func (w *haResponseWriter) WriteHeaderNow() {
	w.stripMarker()
	w.ResponseWriter.WriteHeaderNow()
}

func (w *haResponseWriter) Write(data []byte) (int, error) {
	w.stripMarker()
	return w.ResponseWriter.Write(data)
}

func (w *haResponseWriter) WriteString(data string) (int, error) {
	w.stripMarker()
	return w.ResponseWriter.WriteString(data)
}

func (w *haResponseWriter) Flush() { _ = w.FlushError() }

func (w *haResponseWriter) FlushError() error {
	w.stripMarker()
	return httpwire.FlushResponse(w.ResponseWriter)
}

func (w *haResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, errHijack := w.ResponseWriter.Hijack()
	if errHijack == nil {
		conn = w.admission.RegisterHijacked(conn)
		if conn == nil {
			return nil, nil, net.ErrClosed
		}
	}
	return conn, rw, errHijack
}

// registerHAProbeRoutes adds /livez, /startupz, /readyz and /ready-k8s in HA mode.
func (s *Server) registerHAProbeRoutes() {
	client := ha.Default()
	if s == nil || s.engine == nil || client == nil {
		return
	}
	registerHAProbes(s.engine, client)
}

func registerHAProbes(engine *gin.Engine, client *ha.Client) {
	probe := func(path string, handler gin.HandlerFunc) {
		engine.GET(path, handler)
		engine.HEAD(path, handler)
	}
	probe("/livez", func(c *gin.Context) {
		haProbeStatus(c, http.StatusOK, gin.H{"status": "ok"})
	})
	probe("/startupz", func(c *gin.Context) {
		if client.Started() {
			haProbeStatus(c, http.StatusOK, gin.H{"status": "started"})
			return
		}
		haProbeStatus(c, http.StatusServiceUnavailable, gin.H{"status": "starting"})
	})
	probe("/readyz", func(c *gin.Context) {
		state, incarnation := client.ReadyState()
		code := http.StatusServiceUnavailable
		if state == ha.StateServing {
			code = http.StatusOK
		}
		haProbeStatus(c, code, gin.H{"state": state, "incarnation": incarnation})
	})
	probe("/ready-k8s", func(c *gin.Context) {
		state, incarnation := client.ReadyState()
		code := http.StatusServiceUnavailable
		if state == ha.StateServing || state == ha.StateStandby {
			code = http.StatusOK
		}
		haProbeStatus(c, code, gin.H{"state": state, "incarnation": incarnation})
	})
}

func haProbeStatus(c *gin.Context, code int, body gin.H) {
	c.Header("Cache-Control", "no-store")
	if c.Request.Method == http.MethodHead {
		c.Status(code)
		return
	}
	c.JSON(code, body)
}
