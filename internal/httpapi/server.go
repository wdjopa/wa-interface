// Package httpapi exposes the REST API, the MCP endpoint, the pairing page and the dashboard.
package httpapi

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"wa-interface/internal/app"
)

//go:embed static
var static embed.FS

type Server struct {
	svc     *app.Service
	log     *slog.Logger
	version string
}

func New(svc *app.Service, log *slog.Logger, version string) *Server {
	return &Server{svc: svc, log: log, version: version}
}

type ctxKey struct{}

func principal(r *http.Request) *app.Principal { return r.Context().Value(ctxKey{}).(*app.Principal) }

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	auth := s.auth

	// Public
	mux.HandleFunc("GET /{$}", s.home)
	mux.HandleFunc("GET /claim/{token}", s.serveStatic("static/index.html", "text/html; charset=utf-8"))
	mux.HandleFunc("GET /robots.txt", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "User-agent: *\nAllow: /\nDisallow: /pair/\nDisallow: /claim/\n")
	})
	mux.HandleFunc("GET /pair/{token}", s.serveStatic("static/pair.html", "text/html; charset=utf-8"))
	mux.HandleFunc("GET /llms.txt", s.serveStatic("static/llms.txt", "text/plain; charset=utf-8"))
	mux.HandleFunc("GET /openapi.yaml", s.serveStatic("static/openapi.yaml", "application/yaml"))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	mux.HandleFunc("GET /v1", s.index)
	mux.HandleFunc("POST /v1/signup", s.signup)
	mux.HandleFunc("GET /v1/claims/{token}", s.claimInfo)
	mux.HandleFunc("GET /v1/auth/methods", s.authMethods)
	mux.HandleFunc("POST /v1/auth/whatsapp/start", s.startLogin(s.startWhatsApp))
	mux.HandleFunc("POST /v1/auth/email/start", s.startLogin(s.startEmail))
	mux.HandleFunc("POST /v1/auth/email/verify", s.verifyEmail)
	mux.HandleFunc("POST /v1/auth/google/start", s.startLogin(s.startGoogle))
	mux.HandleFunc("POST /v1/auth/complete", s.completeLogin)
	mux.HandleFunc("GET /auth/google/callback", s.googleCallback)
	mux.HandleFunc("GET /pair/{token}/state", s.pairState)
	mux.HandleFunc("GET /pair/{token}/qr.png", s.pairQR)
	mux.HandleFunc("POST /pair/{token}/start", s.pairStart)
	mux.HandleFunc("POST /pair/{token}/code", s.pairCode)

	// Account
	mux.Handle("GET /v1/me", auth(s.me))
	mux.Handle("PATCH /v1/me", auth(s.updateMe))
	mux.Handle("POST /v1/claim", auth(s.newClaim))
	mux.Handle("POST /v1/auth/signout", auth(s.signOut))
	mux.Handle("GET /v1/keys", auth(s.listKeys))
	mux.Handle("POST /v1/keys", auth(s.createKey))
	mux.Handle("DELETE /v1/keys/{id}", auth(s.revokeKey))

	// Numbers
	mux.Handle("GET /v1/numbers", auth(s.listNumbers))
	mux.Handle("POST /v1/numbers", auth(s.createNumber))
	mux.Handle("GET /v1/numbers/{id}", auth(s.getNumber))
	mux.Handle("PATCH /v1/numbers/{id}", auth(s.updateNumber))
	mux.Handle("DELETE /v1/numbers/{id}", auth(s.deleteNumber))
	mux.Handle("POST /v1/numbers/{id}/pair", auth(s.startPairing))
	mux.Handle("GET /v1/numbers/{id}/qr", auth(s.qr))
	mux.Handle("POST /v1/numbers/{id}/pair-code", auth(s.pairCodeAuth))
	mux.Handle("POST /v1/numbers/{id}/logout", auth(s.logout))
	mux.Handle("POST /v1/numbers/{id}/reconnect", auth(s.reconnect))
	mux.Handle("POST /v1/numbers/{id}/check", auth(s.check))
	mux.Handle("GET /v1/numbers/{id}/contacts", auth(s.contacts))
	mux.Handle("GET /v1/numbers/{id}/chats", auth(s.chats))
	mux.Handle("POST /v1/numbers/{id}/chats/{chat}/read", auth(s.markRead))
	mux.Handle("POST /v1/numbers/{id}/chats/{chat}/typing", auth(s.typing))
	mux.Handle("GET /v1/numbers/{id}/messages", auth(s.listMessages))
	mux.Handle("POST /v1/numbers/{id}/messages", auth(s.send))
	mux.Handle("GET /v1/numbers/{id}/messages/{msg}", auth(s.getMessage))
	mux.Handle("GET /v1/numbers/{id}/messages/{msg}/media", auth(s.media))

	// Webhooks & events
	mux.Handle("GET /v1/webhooks", auth(s.listWebhooks))
	mux.Handle("POST /v1/webhooks", auth(s.createWebhook))
	mux.Handle("GET /v1/webhooks/{id}", auth(s.getWebhook))
	mux.Handle("PATCH /v1/webhooks/{id}", auth(s.updateWebhook))
	mux.Handle("DELETE /v1/webhooks/{id}", auth(s.deleteWebhook))
	mux.Handle("POST /v1/webhooks/{id}/test", auth(s.testWebhook))
	mux.Handle("POST /v1/webhooks/{id}/rotate-secret", auth(s.rotateSecret))
	mux.Handle("GET /v1/webhooks/{id}/deliveries", auth(s.deliveries))
	mux.Handle("POST /v1/webhooks/{id}/deliveries/{delivery}/retry", auth(s.retryDelivery))
	mux.Handle("GET /v1/events", auth(s.events))

	// Admin
	mux.Handle("GET /v1/admin/accounts", auth(s.adminAccounts))
	mux.Handle("DELETE /v1/admin/accounts/{id}", auth(s.adminDeleteAccount))
	mux.Handle("GET /v1/admin/invites", auth(s.adminInvites))
	mux.Handle("POST /v1/admin/invites", auth(s.adminCreateInvite))
	mux.Handle("DELETE /v1/admin/invites/{id}", auth(s.adminDeleteInvite))

	mux.Handle("GET /v1/admin/login-number", auth(s.loginNumber))
	mux.Handle("PUT /v1/admin/login-number", auth(s.setLoginNumber))

	// MCP (Model Context Protocol, streamable HTTP, stateless)
	mux.Handle("POST /mcp", s.mcpAuth(http.HandlerFunc(s.mcp)))
	mux.HandleFunc("GET /mcp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", "POST")
		writeError(w, &app.Error{Status: 405, Code: "method_not_allowed", Message: "MCP endpoint: send JSON-RPC requests with POST"})
	})

	return s.recoverer(s.cors(s.logRequests(mux)))
}

// ---------- middleware ----------

func apiKeyFrom(r *http.Request) string {
	if h := r.Header.Get("Authorization"); h != "" {
		if after, ok := strings.CutPrefix(h, "Bearer "); ok {
			return strings.TrimSpace(after)
		}
	}
	return r.Header.Get("X-API-Key")
}

func (s *Server) auth(h func(http.ResponseWriter, *http.Request)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := s.svc.Authenticate(r.Context(), apiKeyFrom(r))
		if err != nil {
			s.fail(w, r, err)
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, p)))
	})
}

func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, X-API-Key, Content-Type, Mcp-Session-Id, Mcp-Protocol-Version")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) { w.status = code; w.ResponseWriter.WriteHeader(code) }

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(sw, r)
		if r.URL.Path != "/healthz" && !strings.HasSuffix(r.URL.Path, "/state") {
			s.log.Info("http", "method", r.Method, "path", logPath(r.URL.Path), "status", sw.status, "ms", time.Since(start).Milliseconds())
		}
	})
}

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				s.log.Error("panic", "err", v, "stack", string(debug.Stack()))
				writeError(w, &app.Error{Status: 500, Code: "internal_error", Message: "internal error"})
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// ---------- helpers ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, e *app.Error) {
	writeJSON(w, e.Status, map[string]any{"error": e})
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	e := app.AsError(err)
	if e.Status >= 500 {
		s.log.Error("request failed", "path", logPath(r.URL.Path), "err", err)
	}
	writeError(w, e)
}

func readJSON(r *http.Request, v any, maxBytes int64) error {
	body := http.MaxBytesReader(nil, r.Body, maxBytes)
	data, err := io.ReadAll(body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return app.BadRequest("request body too large")
		}
		return app.BadRequest("could not read body")
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, v); err != nil {
		return app.BadRequest("invalid JSON body: %v", err)
	}
	return nil
}

func qInt(r *http.Request, key string, def int) int {
	if v := r.URL.Query().Get(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func qBool(r *http.Request, key string) bool {
	b, _ := strconv.ParseBool(r.URL.Query().Get(key))
	return b
}

func (s *Server) serveStatic(path, ctype string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := static.ReadFile(path)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if strings.HasSuffix(path, ".txt") || strings.HasSuffix(path, ".yaml") {
			data = []byte(strings.ReplaceAll(string(data), "{{PUBLIC_URL}}", s.svc.Cfg.PublicURL))
		}
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Cache-Control", "no-cache")
		if strings.HasSuffix(path, ".html") {
			w.Header().Set("X-Frame-Options", "DENY")
			w.Header().Set("Referrer-Policy", "no-referrer")
		}
		_, _ = w.Write(data)
	}
}
