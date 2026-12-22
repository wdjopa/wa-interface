package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"wa-interface/internal/app"
	"wa-interface/internal/db"
	"wa-interface/internal/wa"
)

const smallBody = 1 << 20 // 1 MB

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	base := s.svc.Cfg.PublicURL
	writeJSON(w, 200, map[string]any{
		"name": "wa-interface", "version": s.version,
		"description": "Multi-number WhatsApp gateway: API keys, webhooks and an MCP endpoint for AI agents.",
		"auth":        "Authorization: Bearer <api key>",
		"docs":        base + "/llms.txt", "openapi": base + "/openapi.yaml", "mcp": base + "/mcp",
		"signup": "POST " + base + "/v1/signup {name, kind: human|agent, connect_number?, phone?, webhook_url?} (no key needed)",
	})
}

// ---------- signup & account ----------

func (s *Server) signup(w http.ResponseWriter, r *http.Request) {
	var in app.SignupInput
	if err := readJSON(r, &in, smallBody); err != nil {
		s.fail(w, r, err)
		return
	}
	res, err := s.svc.Signup(r.Context(), clientIP(r), &in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, 201, res)
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	reply(s, w, r)(s.svc.Me(r.Context(), principal(r)))
}

func (s *Server) updateMe(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &in, smallBody); err != nil {
		s.fail(w, r, err)
		return
	}
	reply(s, w, r)(s.svc.UpdateMe(r.Context(), principal(r), in.Name))
}

func (s *Server) listKeys(w http.ResponseWriter, r *http.Request) {
	list(s, w, r, "keys")(s.svc.ListKeys(r.Context(), principal(r)))
}

func (s *Server) createKey(w http.ResponseWriter, r *http.Request) {
	var in app.KeyInput
	if err := readJSON(r, &in, smallBody); err != nil {
		s.fail(w, r, err)
		return
	}
	created(s, w, r)(s.svc.CreateKey(r.Context(), principal(r), &in))
}

func (s *Server) revokeKey(w http.ResponseWriter, r *http.Request) {
	noContent(s, w, r, s.svc.RevokeKey(r.Context(), principal(r), r.PathValue("id")))
}

// ---------- numbers ----------

func (s *Server) listNumbers(w http.ResponseWriter, r *http.Request) {
	list(s, w, r, "numbers")(s.svc.ListNumbers(r.Context(), principal(r), qBool(r, "all")))
}

func (s *Server) createNumber(w http.ResponseWriter, r *http.Request) {
	var in app.NumberInput
	if err := readJSON(r, &in, smallBody); err != nil {
		s.fail(w, r, err)
		return
	}
	created(s, w, r)(s.svc.CreateNumber(r.Context(), principal(r), &in))
}

func (s *Server) getNumber(w http.ResponseWriter, r *http.Request) {
	reply(s, w, r)(s.svc.GetNumber(r.Context(), principal(r), r.PathValue("id")))
}

func (s *Server) updateNumber(w http.ResponseWriter, r *http.Request) {
	var in app.NumberInput
	if err := readJSON(r, &in, smallBody); err != nil {
		s.fail(w, r, err)
		return
	}
	reply(s, w, r)(s.svc.UpdateNumber(r.Context(), principal(r), r.PathValue("id"), &in))
}

func (s *Server) deleteNumber(w http.ResponseWriter, r *http.Request) {
	noContent(s, w, r, s.svc.DeleteNumber(r.Context(), principal(r), r.PathValue("id")))
}

func (s *Server) startPairing(w http.ResponseWriter, r *http.Request) {
	reply(s, w, r)(s.svc.StartPairing(r.Context(), principal(r), r.PathValue("id")))
}

func (s *Server) qr(w http.ResponseWriter, r *http.Request) {
	reply(s, w, r)(s.svc.QR(r.Context(), principal(r), r.PathValue("id")))
}

func (s *Server) pairCodeAuth(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Phone string `json:"phone"`
	}
	if err := readJSON(r, &in, smallBody); err != nil {
		s.fail(w, r, err)
		return
	}
	code, err := s.svc.PairCode(r.Context(), principal(r), r.PathValue("id"), in.Phone)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]string{"code": code, "hint": "On the phone: WhatsApp > Linked devices > Link a device > Link with phone number instead, then type this code."})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	reply(s, w, r)(s.svc.Logout(r.Context(), principal(r), r.PathValue("id")))
}

func (s *Server) reconnect(w http.ResponseWriter, r *http.Request) {
	reply(s, w, r)(s.svc.Reconnect(r.Context(), principal(r), r.PathValue("id")))
}

func (s *Server) check(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Phones []string `json:"phones"`
	}
	if err := readJSON(r, &in, smallBody); err != nil {
		s.fail(w, r, err)
		return
	}
	list(s, w, r, "results")(s.svc.Check(r.Context(), principal(r), r.PathValue("id"), in.Phones))
}

func (s *Server) contacts(w http.ResponseWriter, r *http.Request) {
	list(s, w, r, "contacts")(s.svc.Contacts(r.Context(), principal(r), r.PathValue("id")))
}

func (s *Server) chats(w http.ResponseWriter, r *http.Request) {
	list(s, w, r, "chats")(s.svc.ListChats(r.Context(), principal(r), r.PathValue("id"), qInt(r, "limit", 50), qInt(r, "offset", 0), qBool(r, "unread")))
}

func (s *Server) markRead(w http.ResponseWriter, r *http.Request) {
	n, err := s.svc.MarkRead(r.Context(), principal(r), r.PathValue("id"), r.PathValue("chat"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]int{"marked_read": n})
}

func (s *Server) typing(w http.ResponseWriter, r *http.Request) {
	in := struct {
		State string `json:"state"` // typing | recording | paused
	}{State: "typing"}
	if err := readJSON(r, &in, smallBody); err != nil {
		s.fail(w, r, err)
		return
	}
	on := in.State != "paused"
	noContent(s, w, r, s.svc.Typing(r.Context(), principal(r), r.PathValue("id"), r.PathValue("chat"), on, in.State == "recording"))
}

func parseTime(r *http.Request, key string) (*time.Time, error) {
	v := r.URL.Query().Get(key)
	if v == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return nil, app.BadRequest("%s must be an RFC 3339 timestamp", key)
	}
	return &t, nil
}

func (s *Server) listMessages(w http.ResponseWriter, r *http.Request) {
	before, err := parseTime(r, "before")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	after, err := parseTime(r, "after")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	f := db.MessageFilter{Chat: r.URL.Query().Get("chat"), Before: before, After: after, Limit: qInt(r, "limit", 50)}
	list(s, w, r, "messages")(s.svc.ListMessages(r.Context(), principal(r), r.PathValue("id"), f))
}

func (s *Server) send(w http.ResponseWriter, r *http.Request) {
	var in wa.SendRequest
	if err := readJSON(r, &in, 100<<20); err != nil {
		s.fail(w, r, err)
		return
	}
	created(s, w, r)(s.svc.Send(r.Context(), principal(r), r.PathValue("id"), &in))
}

func (s *Server) getMessage(w http.ResponseWriter, r *http.Request) {
	reply(s, w, r)(s.svc.GetMessage(r.Context(), principal(r), r.PathValue("id"), r.PathValue("msg")))
}

func (s *Server) media(w http.ResponseWriter, r *http.Request) {
	data, mime, name, err := s.svc.Media(r.Context(), principal(r), r.PathValue("id"), r.PathValue("msg"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if mime == "" {
		mime = "application/octet-stream"
	}
	w.Header().Set("Content-Type", mime)
	if name != "" {
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", strings.ReplaceAll(name, `"`, "")))
	}
	_, _ = w.Write(data)
}

// ---------- webhooks & events ----------

func (s *Server) listWebhooks(w http.ResponseWriter, r *http.Request) {
	list(s, w, r, "webhooks")(s.svc.ListWebhooks(r.Context(), principal(r)))
}

func (s *Server) createWebhook(w http.ResponseWriter, r *http.Request) {
	var in app.WebhookInput
	if err := readJSON(r, &in, smallBody); err != nil {
		s.fail(w, r, err)
		return
	}
	created(s, w, r)(s.svc.CreateWebhook(r.Context(), principal(r), &in))
}

func (s *Server) getWebhook(w http.ResponseWriter, r *http.Request) {
	reply(s, w, r)(s.svc.GetWebhook(r.Context(), principal(r), r.PathValue("id")))
}

func (s *Server) updateWebhook(w http.ResponseWriter, r *http.Request) {
	var in app.WebhookInput
	if err := readJSON(r, &in, smallBody); err != nil {
		s.fail(w, r, err)
		return
	}
	reply(s, w, r)(s.svc.UpdateWebhook(r.Context(), principal(r), r.PathValue("id"), &in, false))
}

func (s *Server) rotateSecret(w http.ResponseWriter, r *http.Request) {
	reply(s, w, r)(s.svc.UpdateWebhook(r.Context(), principal(r), r.PathValue("id"), &app.WebhookInput{}, true))
}

func (s *Server) deleteWebhook(w http.ResponseWriter, r *http.Request) {
	noContent(s, w, r, s.svc.DeleteWebhook(r.Context(), principal(r), r.PathValue("id")))
}

func (s *Server) testWebhook(w http.ResponseWriter, r *http.Request) {
	reply(s, w, r)(s.svc.TestWebhook(r.Context(), principal(r), r.PathValue("id")))
}

func (s *Server) deliveries(w http.ResponseWriter, r *http.Request) {
	list(s, w, r, "deliveries")(s.svc.Deliveries(r.Context(), principal(r), r.PathValue("id"), qInt(r, "limit", 50)))
}

func (s *Server) retryDelivery(w http.ResponseWriter, r *http.Request) {
	noContent(s, w, r, s.svc.RetryDelivery(r.Context(), principal(r), r.PathValue("id"), r.PathValue("delivery")))
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	q := app.EventsQuery{
		After: int64(qInt(r, "after", 0)), NumberID: r.URL.Query().Get("number_id"), Limit: qInt(r, "limit", 100),
		Wait: time.Duration(qInt(r, "wait", 0)) * time.Second, All: qBool(r, "all"),
	}
	if t := r.URL.Query().Get("types"); t != "" {
		q.Types = strings.Split(t, ",")
	}
	reply(s, w, r)(s.svc.Events(r.Context(), principal(r), q))
}

// ---------- admin ----------

func (s *Server) adminAccounts(w http.ResponseWriter, r *http.Request) {
	list(s, w, r, "accounts")(s.svc.AdminAccounts(r.Context(), principal(r)))
}

func (s *Server) adminDeleteAccount(w http.ResponseWriter, r *http.Request) {
	noContent(s, w, r, s.svc.AdminDeleteAccount(r.Context(), principal(r), r.PathValue("id")))
}

func (s *Server) adminInvites(w http.ResponseWriter, r *http.Request) {
	list(s, w, r, "invites")(s.svc.AdminInvites(r.Context(), principal(r)))
}

func (s *Server) adminCreateInvite(w http.ResponseWriter, r *http.Request) {
	var in app.InviteInput
	if err := readJSON(r, &in, smallBody); err != nil {
		s.fail(w, r, err)
		return
	}
	created(s, w, r)(s.svc.AdminCreateInvite(r.Context(), principal(r), &in))
}

func (s *Server) adminDeleteInvite(w http.ResponseWriter, r *http.Request) {
	noContent(s, w, r, s.svc.AdminDeleteInvite(r.Context(), principal(r), r.PathValue("id")))
}

// ---------- public pairing page ----------

func (s *Server) pairState(w http.ResponseWriter, r *http.Request) {
	reply(s, w, r)(s.svc.PairPage(r.Context(), r.PathValue("token"), false))
}

func (s *Server) pairStart(w http.ResponseWriter, r *http.Request) {
	reply(s, w, r)(s.svc.PairPage(r.Context(), r.PathValue("token"), true))
}

func (s *Server) pairCode(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Phone string `json:"phone"`
	}
	if err := readJSON(r, &in, smallBody); err != nil {
		s.fail(w, r, err)
		return
	}
	code, err := s.svc.PairPageCode(r.Context(), r.PathValue("token"), in.Phone)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]string{"code": code})
}

// ---------- response helpers ----------

func reply(s *Server, w http.ResponseWriter, r *http.Request) func(any, error) {
	return func(v any, err error) {
		if err != nil {
			s.fail(w, r, err)
			return
		}
		writeJSON(w, 200, v)
	}
}

func created(s *Server, w http.ResponseWriter, r *http.Request) func(any, error) {
	return func(v any, err error) {
		if err != nil {
			s.fail(w, r, err)
			return
		}
		writeJSON(w, 201, v)
	}
}

func list(s *Server, w http.ResponseWriter, r *http.Request, key string) func(any, error) {
	return func(v any, err error) {
		if err != nil {
			s.fail(w, r, err)
			return
		}
		writeJSON(w, 200, map[string]any{key: v})
	}
}

func noContent(s *Server, w http.ResponseWriter, r *http.Request, err error) {
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
