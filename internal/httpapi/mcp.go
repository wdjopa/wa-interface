package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"wa-interface/internal/app"
	"wa-interface/internal/db"
	"wa-interface/internal/wa"
)

// Minimal stateless MCP server (JSON-RPC 2.0 over streamable HTTP, JSON responses only).

var mcpVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

const mcpInstructions = `wa-interface lets you operate WhatsApp numbers. Typical flow:
0. No API key? Call create_account: it is open to everyone and returns a key, a claim link to give to your human, and optionally a WhatsApp pairing link and a webhook. Then either reconnect with "Authorization: Bearer <key>" or pass the key as the api_key argument of every other tool.
1. list_numbers to see the numbers you can use (status must be "connected" to send).
2. To add a number: add_number, then give the returned pair_url to the phone's owner; they scan the QR code in WhatsApp > Linked devices.
3. Read conversations with list_chats / list_messages; send with send_message (to = phone in international format or a chat id).
4. Get new activity with get_events (pass after = next_after from the previous call, wait_seconds up to 30 to long-poll), or register a webhook with create_webhook.
Be careful: messages are really sent from the person's WhatsApp. Avoid unsolicited bulk messaging, which gets numbers banned.`

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErr         `json:"error,omitempty"`
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	run         func(ctx context.Context, p *app.Principal, a args) (any, error)
}

type args map[string]any

func (a args) str(k string) string {
	if v, ok := a[k].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func (a args) num(k string, def int) int {
	if v, ok := a[k].(float64); ok {
		return int(v)
	}
	return def
}

func (a args) boolean(k string) bool { v, _ := a[k].(bool); return v }

func (a args) strs(k string) []string {
	out := []string{}
	if list, ok := a[k].([]any); ok {
		for _, x := range list {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func obj(props map[string]any, required ...string) map[string]any {
	o := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		o["required"] = required
	}
	return o
}

func str(desc string) map[string]any  { return map[string]any{"type": "string", "description": desc} }
func intg(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }

var numberIDProp = str("Number id (num_...) from list_numbers")

func (s *Server) tools() []*mcpTool {
	svc := s.svc
	return []*mcpTool{
		{Name: "whoami", Description: "Show the account and API key in use, with its scopes.",
			InputSchema: obj(map[string]any{}),
			run:         func(ctx context.Context, p *app.Principal, a args) (any, error) { return svc.Me(ctx, p) }},
		{Name: "list_numbers", Description: "List the WhatsApp numbers this key can use, with their status (connected, pairing, logged_out...).",
			InputSchema: obj(map[string]any{}),
			run: func(ctx context.Context, p *app.Principal, a args) (any, error) {
				return svc.ListNumbers(ctx, p, false)
			}},
		{Name: "add_number", Description: "Add a WhatsApp number. Returns pairing.pair_url: give it to the phone's owner, who opens it on a computer and scans the QR code with WhatsApp (Linked devices).",
			InputSchema: obj(map[string]any{"label": str("Who or what this number is for, e.g. 'Alice - sales'"), "phone": str("Optional phone number to link (+237699000000): also returns pairing.code to type on that phone instead of scanning")}, "label"),
			run: func(ctx context.Context, p *app.Principal, a args) (any, error) {
				l := a.str("label")
				return svc.CreateNumber(ctx, p, &app.NumberInput{Label: &l, Phone: a.str("phone")})
			}},
		{Name: "get_number", Description: "Get one number's details and live status.",
			InputSchema: obj(map[string]any{"number_id": numberIDProp}, "number_id"),
			run: func(ctx context.Context, p *app.Principal, a args) (any, error) {
				return svc.GetNumber(ctx, p, a.str("number_id"))
			}},
		{Name: "restart_pairing", Description: "Start pairing again for a number that is pending, logged out or whose link expired. Returns a new pair_url.",
			InputSchema: obj(map[string]any{"number_id": numberIDProp}, "number_id"),
			run: func(ctx context.Context, p *app.Principal, a args) (any, error) {
				return svc.StartPairing(ctx, p, a.str("number_id"))
			}},
		{Name: "send_message", Description: "Send a WhatsApp message (text, or media by URL with optional caption) from one of your numbers.",
			InputSchema: obj(map[string]any{
				"number_id":  numberIDProp,
				"to":         str("Recipient phone in international format (+237699000000) or chat id (...@s.whatsapp.net, ...@g.us)"),
				"text":       str("Message text, or the caption when media_url is set"),
				"reply_to":   str("Optional id of the message to quote"),
				"media_url":  str("Optional public URL of an image, video, audio or document to send"),
				"media_type": map[string]any{"type": "string", "enum": []string{"image", "video", "audio", "document", "sticker"}, "description": "Optional, inferred from the file if omitted"},
				"file_name":  str("Optional file name for documents"),
			}, "number_id", "to"),
			run: func(ctx context.Context, p *app.Principal, a args) (any, error) {
				req := &wa.SendRequest{To: a.str("to"), Text: a.str("text"), ReplyTo: a.str("reply_to")}
				if u := a.str("media_url"); u != "" {
					req.Media = &wa.MediaInput{URL: u, Type: a.str("media_type"), FileName: a.str("file_name")}
				}
				return svc.Send(ctx, p, a.str("number_id"), req)
			}},
		{Name: "react_to_message", Description: "React to a message with an emoji (empty emoji removes the reaction).",
			InputSchema: obj(map[string]any{"number_id": numberIDProp, "chat": str("Chat id or phone"), "message_id": str("Message id"), "emoji": str("Emoji, e.g. 👍")}, "number_id", "chat", "message_id", "emoji"),
			run: func(ctx context.Context, p *app.Principal, a args) (any, error) {
				return svc.Send(ctx, p, a.str("number_id"), &wa.SendRequest{To: a.str("chat"), Reaction: &wa.ReactionInput{MessageID: a.str("message_id"), Emoji: a.str("emoji")}})
			}},
		{Name: "list_chats", Description: "List recent conversations of a number, most recent first.",
			InputSchema: obj(map[string]any{"number_id": numberIDProp, "unread_only": map[string]any{"type": "boolean"}, "limit": intg("Max 200, default 50"), "offset": intg("Pagination offset")}, "number_id"),
			run: func(ctx context.Context, p *app.Principal, a args) (any, error) {
				return svc.ListChats(ctx, p, a.str("number_id"), a.num("limit", 50), a.num("offset", 0), a.boolean("unread_only"))
			}},
		{Name: "list_messages", Description: "List stored messages of a number, newest first, optionally for one chat. Only messages received or sent since the number was connected are available.",
			InputSchema: obj(map[string]any{"number_id": numberIDProp, "chat": str("Optional chat id or phone"), "limit": intg("Max 200, default 50"), "before": str("Optional RFC 3339 timestamp for pagination")}, "number_id"),
			run: func(ctx context.Context, p *app.Principal, a args) (any, error) {
				f := db.MessageFilter{Chat: a.str("chat"), Limit: a.num("limit", 50)}
				if b := a.str("before"); b != "" {
					t, err := time.Parse(time.RFC3339, b)
					if err != nil {
						return nil, app.BadRequest("before must be RFC 3339")
					}
					f.Before = &t
				}
				return svc.ListMessages(ctx, p, a.str("number_id"), f)
			}},
		{Name: "mark_chat_read", Description: "Mark all unread incoming messages of a chat as read (blue ticks).",
			InputSchema: obj(map[string]any{"number_id": numberIDProp, "chat": str("Chat id or phone")}, "number_id", "chat"),
			run: func(ctx context.Context, p *app.Principal, a args) (any, error) {
				n, err := svc.MarkRead(ctx, p, a.str("number_id"), a.str("chat"))
				return map[string]int{"marked_read": n}, err
			}},
		{Name: "set_typing", Description: "Show 'typing…' (or 'recording audio…') in a chat, or stop it with state=paused.",
			InputSchema: obj(map[string]any{"number_id": numberIDProp, "chat": str("Chat id or phone"), "state": map[string]any{"type": "string", "enum": []string{"typing", "recording", "paused"}}}, "number_id", "chat"),
			run: func(ctx context.Context, p *app.Principal, a args) (any, error) {
				st := a.str("state")
				return map[string]bool{"ok": true}, svc.Typing(ctx, p, a.str("number_id"), a.str("chat"), st != "paused", st == "recording")
			}},
		{Name: "list_contacts", Description: "List the contacts known to a connected number.",
			InputSchema: obj(map[string]any{"number_id": numberIDProp}, "number_id"),
			run: func(ctx context.Context, p *app.Principal, a args) (any, error) {
				return svc.Contacts(ctx, p, a.str("number_id"))
			}},
		{Name: "check_phones", Description: "Check which phone numbers have WhatsApp.",
			InputSchema: obj(map[string]any{"number_id": numberIDProp, "phones": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}, "number_id", "phones"),
			run: func(ctx context.Context, p *app.Principal, a args) (any, error) {
				return svc.Check(ctx, p, a.str("number_id"), a.strs("phones"))
			}},
		{Name: "get_events", Description: "Get new events (messages received/sent, delivery status, connection changes) after a cursor. Start with after=0 or the latest known seq; pass next_after back next time. wait_seconds (max 30) waits for new events.",
			InputSchema: obj(map[string]any{"after": intg("Cursor: return events with seq greater than this"), "types": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "e.g. [\"message.received\"] or [\"message.*\"]"}, "number_id": str("Optional number filter"), "limit": intg("Max 500, default 100"), "wait_seconds": intg("Long-poll up to 30 s")}),
			run: func(ctx context.Context, p *app.Principal, a args) (any, error) {
				return svc.Events(ctx, p, app.EventsQuery{After: int64(a.num("after", 0)), Types: a.strs("types"), NumberID: a.str("number_id"), Limit: a.num("limit", 100), Wait: time.Duration(a.num("wait_seconds", 0)) * time.Second})
			}},
		{Name: "list_webhooks", Description: "List webhooks registered on this account.",
			InputSchema: obj(map[string]any{}),
			run:         func(ctx context.Context, p *app.Principal, a args) (any, error) { return svc.ListWebhooks(ctx, p) }},
		{Name: "create_webhook", Description: "Register a URL that receives events as signed HTTP POSTs. The returned secret is shown once: use it to verify X-WAI-Signature.",
			InputSchema: obj(map[string]any{"url": str("https URL to call"), "events": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Event types, or *, message.*, number.* (default *)"}, "number_id": str("Optional: only events of this number"), "description": str("Optional note")}, "url"),
			run: func(ctx context.Context, p *app.Principal, a args) (any, error) {
				u, d := a.str("url"), a.str("description")
				in := &app.WebhookInput{URL: &u, Events: a.strs("events"), Description: &d}
				if n := a.str("number_id"); n != "" {
					in.NumberID = &n
				}
				return svc.CreateWebhook(ctx, p, in)
			}},
		{Name: "delete_webhook", Description: "Delete a webhook.",
			InputSchema: obj(map[string]any{"webhook_id": str("Webhook id (whk_...)")}, "webhook_id"),
			run: func(ctx context.Context, p *app.Principal, a args) (any, error) {
				return map[string]bool{"deleted": true}, svc.DeleteWebhook(ctx, p, a.str("webhook_id"))
			}},
		{Name: "test_webhook", Description: "Send a webhook.test event to a webhook.",
			InputSchema: obj(map[string]any{"webhook_id": str("Webhook id (whk_...)")}, "webhook_id"),
			run: func(ctx context.Context, p *app.Principal, a args) (any, error) {
				return svc.TestWebhook(ctx, p, a.str("webhook_id"))
			}},
	}
}

type ipKey struct{}

// openTools work without an API key.
func (s *Server) openTools() []*mcpTool {
	return []*mcpTool{
		{Name: "create_account", Description: "Create a wa-interface account for your human (free, no key or invitation needed). Returns api_key.key (shown once, store it) and claim.claim_url: give that link to your human so they own the account. Set connect_number to also get a WhatsApp pairing link and QR code, and webhook_url to receive messages.",
			InputSchema: obj(map[string]any{
				"name":           str("Name of the person or project the account is for"),
				"connect_number": map[string]any{"type": "boolean", "description": "Also add a WhatsApp number and return its pairing link"},
				"phone":          str("Optional phone number to link (+237699000000): also returns pairing.code to type on that phone instead of scanning"),
				"webhook_url":    str("Optional https URL that will receive events"),
				"webhook_events": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Default: all. E.g. [\"message.received\"]"},
				"invite_code":    str("Only if this server has closed open signup"),
			}, "name"),
			run: func(ctx context.Context, _ *app.Principal, a args) (any, error) {
				ip, _ := ctx.Value(ipKey{}).(string)
				return s.svc.Signup(ctx, ip, &app.SignupInput{Name: a.str("name"), Kind: "agent", ConnectNumber: a.boolean("connect_number"), Phone: a.str("phone"),
					WebhookURL: a.str("webhook_url"), WebhookEvents: a.strs("webhook_events"), InviteCode: a.str("invite_code")})
			}},
	}
}

// toolsFor lists the tools of a connection. Without a key on the connection, tools take it as an argument.
func (s *Server) toolsFor(p *app.Principal) []*mcpTool {
	if p != nil {
		return s.tools()
	}
	out := s.openTools()
	for _, t := range s.tools() {
		props := t.InputSchema["properties"].(map[string]any)
		props["api_key"] = str("Your API key (wai_...) from create_account. Not needed if the connection sends it as a Bearer token.")
		req, _ := t.InputSchema["required"].([]string)
		t.InputSchema["required"] = append([]string{"api_key"}, req...)
		run := t.run
		t.run = func(ctx context.Context, _ *app.Principal, a args) (any, error) {
			p, err := s.svc.Authenticate(ctx, a.str("api_key"))
			if err != nil {
				return nil, err
			}
			return run(ctx, p, a)
		}
		out = append(out, t)
	}
	return out
}

func (s *Server) mcpAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := s.optionalPrincipal(r)
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="wa-interface"`)
			s.fail(w, r, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(context.WithValue(r.Context(), ctxKey{}, p), ipKey{}, clientIP(r))))
	})
}

func (s *Server) mcp(w http.ResponseWriter, r *http.Request) {
	var raw json.RawMessage
	if err := readJSON(r, &raw, 1<<20); err != nil || len(raw) == 0 {
		writeJSON(w, 400, rpcResp{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcErr{Code: -32700, Message: "parse error"}})
		return
	}
	p := principal(r)
	if strings.HasPrefix(strings.TrimSpace(string(raw)), "[") {
		var batch []rpcReq
		if err := json.Unmarshal(raw, &batch); err != nil {
			writeJSON(w, 400, rpcResp{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcErr{Code: -32700, Message: "parse error"}})
			return
		}
		out := []rpcResp{}
		for _, req := range batch {
			if resp := s.rpc(r.Context(), p, &req); resp != nil {
				out = append(out, *resp)
			}
		}
		if len(out) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeJSON(w, 200, out)
		return
	}
	var req rpcReq
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSON(w, 400, rpcResp{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcErr{Code: -32600, Message: "invalid request"}})
		return
	}
	resp := s.rpc(r.Context(), p, &req)
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSON(w, 200, resp)
}

func (s *Server) rpc(ctx context.Context, p *app.Principal, req *rpcReq) *rpcResp {
	if len(req.ID) == 0 {
		return nil // notification
	}
	resp := &rpcResp{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &params)
		v := "2025-06-18"
		if slices.Contains(mcpVersions, params.ProtocolVersion) {
			v = params.ProtocolVersion
		}
		resp.Result = map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "wa-interface", "version": s.version},
			"instructions":    mcpInstructions,
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": s.toolsFor(p)}
	case "tools/call":
		var params struct {
			Name      string `json:"name"`
			Arguments args   `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			resp.Error = &rpcErr{Code: -32602, Message: "invalid params"}
			return resp
		}
		var tool *mcpTool
		for _, t := range s.toolsFor(p) {
			if t.Name == params.Name {
				tool = t
			}
		}
		if tool == nil {
			resp.Error = &rpcErr{Code: -32602, Message: "unknown tool: " + params.Name}
			return resp
		}
		if params.Arguments == nil {
			params.Arguments = args{}
		}
		out, err := tool.run(ctx, p, params.Arguments)
		if err != nil {
			e := app.AsError(err)
			text, _ := json.Marshal(map[string]any{"error": e})
			resp.Result = map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": string(text)}}}
			return resp
		}
		text, _ := json.MarshalIndent(out, "", "  ")
		resp.Result = map[string]any{"content": []map[string]string{{"type": "text", "text": string(text)}}}
	case "resources/list":
		resp.Result = map[string]any{"resources": []any{}}
	case "prompts/list":
		resp.Result = map[string]any{"prompts": []any{}}
	default:
		resp.Error = &rpcErr{Code: -32601, Message: "method not found: " + req.Method}
	}
	return resp
}
