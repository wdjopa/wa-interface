package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"

	"wa-interface/internal/app"
	"wa-interface/internal/config"
	"wa-interface/internal/db"
	"wa-interface/internal/events"
	"wa-interface/internal/wa"
)

type env struct {
	t    *testing.T
	svc  *app.Service
	srv  *httptest.Server
	mail chan string
	ip   string
}

func setup(t *testing.T) *env {
	dsn := os.Getenv("WAI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("WAI_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	d, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	if _, err := d.Pool.Exec(ctx, `TRUNCATE wai_accounts, wai_settings, wai_invites CASCADE`); err != nil {
		t.Fatal(err)
	}
	container := sqlstore.NewWithDB(stdlib.OpenDBFromPool(d.Pool), "postgres", waLog.Noop)
	if err := container.Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	e := &env{t: t, mail: make(chan string, 10), ip: "203.0.113.1"}
	host, port := e.fakeSMTP()
	cfg := &config.Config{OpenSignup: true, MaxNumbersUnverified: 1, MaxNumbersVerified: 3, SMTPHost: host, SMTPPort: port, SMTPFrom: "wa <no-reply@test.local>",
		GoogleClientID: "gid", GoogleClientSecret: "gsecret", AdminKey: "wai_admin_test_0123456789abcdef0123456789"}
	bus := events.NewBus(d, log)
	m := wa.NewManager(wa.Options{DB: d, Bus: bus, Container: container, Log: log, WALog: waLog.Noop, DeviceName: "test", HTTP: http.DefaultClient})
	t.Cleanup(m.Shutdown)
	e.svc = app.New(d, m, bus, cfg)
	e.srv = httptest.NewServer(New(e.svc, log, "test").Handler())
	t.Cleanup(e.srv.Close)
	cfg.PublicURL = e.srv.URL
	if err := e.svc.BootstrapAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) fakeSMTP() (string, int) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				fmt.Fprint(c, "220 test\r\n")
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					switch {
					case strings.HasPrefix(line, "DATA"):
						fmt.Fprint(c, "354 go\r\n")
						var b strings.Builder
						for {
							l, err := r.ReadString('\n')
							if err != nil {
								return
							}
							if l == ".\r\n" {
								break
							}
							b.WriteString(l)
						}
						e.mail <- b.String()
						fmt.Fprint(c, "250 ok\r\n")
					case strings.HasPrefix(line, "QUIT"):
						fmt.Fprint(c, "221 bye\r\n")
						return
					default:
						fmt.Fprint(c, "250 ok\r\n")
					}
				}
			}()
		}
	}()
	a := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", a.Port
}

type obj2 = map[string]any

// call sends a JSON request and returns the status and decoded body.
func (e *env) call(method, path, key string, body any) (int, obj2) {
	e.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, e.srv.URL+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", e.ip)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	out := obj2{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (e *env) must(want int, method, path, key string, body any) obj2 {
	e.t.Helper()
	code, out := e.call(method, path, key, body)
	if code != want {
		e.t.Fatalf("%s %s: got %d, want %d: %v", method, path, code, want, out)
	}
	return out
}

func get(o obj2, path string) string {
	var v any = o
	for _, p := range strings.Split(path, ".") {
		m, _ := v.(map[string]any)
		v = m[p]
	}
	s, _ := v.(string)
	return s
}

func (e *env) emailLogin(email, claim, bearer string) (int, obj2) {
	e.t.Helper()
	h := e.must(201, "POST", "/v1/auth/email/start", bearer, obj2{"email": email, "claim_token": claim})
	var msg string
	select {
	case msg = <-e.mail:
	case <-time.After(5 * time.Second):
		e.t.Fatal("no email received")
	}
	code := regexp.MustCompile(`: (\d{6})\r\n`).FindStringSubmatch(msg)[1]
	return e.call("POST", "/v1/auth/email/verify", "", obj2{"login_id": h["login_id"], "secret": h["secret"], "code": code})
}

func claimToken(o obj2) string {
	u := get(o, "claim.claim_url")
	return u[strings.LastIndex(u, "/")+1:]
}

func TestAgentSignupThenHumanClaims(t *testing.T) {
	e := setup(t)
	r := e.must(201, "POST", "/v1/signup", "", obj2{"name": "Alice", "kind": "agent", "connect_number": true, "webhook_url": "https://example.com/hook", "webhook_events": []string{"message.received"}})
	key := get(r, "api_key.key")
	if key == "" || get(r, "webhook.secret") == "" || get(r, "pairing.pair_url") == "" || get(r, "pairing.qr_url") == "" {
		t.Fatalf("incomplete signup: %v", r)
	}
	if c, _ := e.call("POST", "/v1/numbers", key, obj2{"label": "2nd"}); c != 403 {
		t.Fatalf("unclaimed account got a second number: %d", c)
	}
	token := claimToken(r)
	if got := e.must(200, "GET", "/v1/claims/"+token, "", nil); got["account_name"] != "Alice" {
		t.Fatalf("claim info: %v", got)
	}
	// Two people start with the same claim link: only the first to finish becomes the owner.
	late := e.must(201, "POST", "/v1/auth/email/start", "", obj2{"email": "late@example.com", "claim_token": token})
	lateCode := regexp.MustCompile(`: (\d{6})\r\n`).FindStringSubmatch(<-e.mail)[1]
	c, first := e.emailLogin("alice@example.com", token, "")
	if c != 200 || get(first, "account.id") != get(r, "account.id") {
		t.Fatalf("claim failed: %d %v", c, first)
	}
	if c, out := e.call("POST", "/v1/auth/email/verify", "", obj2{"login_id": late["login_id"], "secret": late["secret"], "code": lateCode}); c != 409 {
		t.Fatalf("second claimant got in: %d %v", c, out)
	}
	e.must(404, "GET", "/v1/claims/"+token, "", nil)
	e.must(409, "POST", "/v1/claim", key, nil)
	e.must(201, "POST", "/v1/numbers", key, obj2{"label": "2nd"}) // limit raised, agent key still works
	// Signing in again finds the same account.
	if _, again := e.emailLogin("Alice@Example.com", "", ""); get(again, "account.id") != get(r, "account.id") {
		t.Fatalf("second sign-in opened another account: %v", again)
	}
}

func TestSignupRejectsBadInputBeforeCreating(t *testing.T) {
	e := setup(t)
	e.must(400, "POST", "/v1/signup", "", obj2{"name": ""})
	e.must(400, "POST", "/v1/signup", "", obj2{"name": "x", "webhook_url": "ftp://nope"})
	e.must(400, "POST", "/v1/signup", "", obj2{"name": "x", "webhook_url": "https://example.com", "webhook_events": []string{"nope"}})
	var n int
	_ = e.svc.DB.Pool.QueryRow(context.Background(), `SELECT count(*) FROM wai_accounts WHERE NOT is_admin`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d accounts created by rejected signups", n)
	}
	e.svc.Cfg.OpenSignup = false
	e.must(403, "POST", "/v1/signup", "", obj2{"name": "x"})
	if c, _ := e.emailLogin("new@example.com", "", ""); c != 403 {
		t.Fatalf("closed signup let a new email in: %d", c)
	}
}

func TestNoClaimWithoutSignInMethod(t *testing.T) {
	e := setup(t)
	e.svc.Cfg.SMTPHost, e.svc.Cfg.GoogleClientID = "", ""
	r := e.must(201, "POST", "/v1/signup", "", obj2{"name": "x"})
	if r["claim"] != nil {
		t.Fatalf("useless claim link: %v", r["claim"])
	}
	e.must(503, "POST", "/v1/claim", get(r, "api_key.key"), nil)
}

func TestSignupRateLimit(t *testing.T) {
	e := setup(t)
	for i := range 11 {
		c, _ := e.call("POST", "/v1/signup", "", obj2{"name": "x"})
		if want := map[bool]int{true: 201, false: 429}[i < 10]; c != want {
			t.Fatalf("signup %d: got %d, want %d", i, c, want)
		}
	}
	e.ip = "198.51.100.7, 203.0.113.1" // forged first entry, same real address
	e.must(429, "POST", "/v1/signup", "", obj2{"name": "x"})
	e.ip = "203.0.113.2"
	e.must(201, "POST", "/v1/signup", "", obj2{"name": "x"})
}

func TestEmailCodeAttempts(t *testing.T) {
	e := setup(t)
	h := e.must(201, "POST", "/v1/auth/email/start", "", obj2{"email": "bob@example.com"})
	code := regexp.MustCompile(`: (\d{6})\r\n`).FindStringSubmatch(<-e.mail)[1]
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	for range 5 {
		e.must(400, "POST", "/v1/auth/email/verify", "", obj2{"login_id": h["login_id"], "secret": h["secret"], "code": wrong})
	}
	e.must(410, "POST", "/v1/auth/email/verify", "", obj2{"login_id": h["login_id"], "secret": h["secret"], "code": code})
	e.must(400, "POST", "/v1/auth/email/start", "", obj2{"email": "a@b.c\r\nBcc: x@y.z"})
}

func TestWhatsAppLogin(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	admin := e.svc.Cfg.AdminKey
	e.must(503, "POST", "/v1/auth/whatsapp/start", "", obj2{})
	num := get(e.must(201, "POST", "/v1/numbers", admin, obj2{"label": "login"}), "number.id")
	if _, err := e.svc.DB.Pool.Exec(ctx, `UPDATE wai_numbers SET phone='237600000000' WHERE id=$1`, num); err != nil {
		t.Fatal(err)
	}
	user := get(e.must(201, "POST", "/v1/signup", "", obj2{"name": "x"}), "api_key.key")
	e.must(403, "PUT", "/v1/admin/login-number", user, obj2{"number_id": num})
	e.must(204, "PUT", "/v1/admin/login-number", admin, obj2{"number_id": num})
	e.must(503, "POST", "/v1/auth/whatsapp/start", "", obj2{}) // chosen but offline
	e.svc.SetOnlineForTest(func(string) bool { return true })

	start := func(body obj2) obj2 { t.Helper(); return e.must(201, "POST", "/v1/auth/whatsapp/start", "", body) }
	sent := func(l obj2, number, phone string) bool {
		u, _ := url.Parse(get(l, "link"))
		return e.svc.InterceptMessage(ctx, wa.Incoming{NumberID: number, Phone: phone, Name: "Carol", Text: u.Query().Get("text")})
	}
	complete := func(l obj2) (int, obj2) {
		return e.call("POST", "/v1/auth/complete", "", obj2{"login_id": l["login_id"], "secret": l["secret"]})
	}
	l := start(obj2{})
	if !strings.HasPrefix(get(l, "link"), "https://wa.me/237600000000?text=") || !strings.HasPrefix(get(l, "qr_image"), "data:image/png;base64,") {
		t.Fatalf("bad start: %v", l)
	}
	if _, r := complete(l); r["status"] != "pending" {
		t.Fatalf("not pending: %v", r)
	}
	if sent(l, "num_other", "237611111111") {
		t.Fatal("a message to another number was consumed")
	}
	if e.svc.InterceptMessage(ctx, wa.Incoming{NumberID: num, Phone: "237611111111", Text: "Bonjour"}) {
		t.Fatal("an ordinary message was consumed")
	}
	if !sent(l, num, "237611111111") {
		t.Fatal("login message not consumed")
	}
	sent(l, num, "237622222222") // replaying the code must not change who signed in
	c, r := complete(l)
	key := get(r, "api_key.key")
	if c != 200 || r["status"] != "complete" || key == "" || r["is_new"] != true || get(r, "account.name") != "Carol" {
		t.Fatalf("complete: %d %v", c, r)
	}
	if c, _ := complete(l); c != 410 {
		t.Fatalf("login used twice: %d", c)
	}
	me := e.must(200, "GET", "/v1/me", key, nil)
	if ids := me["identities"].([]any); len(ids) != 1 || ids[0].(map[string]any)["display"] != "+237611111111" {
		t.Fatalf("identities: %v", ids)
	}
	// Same phone, same account.
	l2 := start(obj2{})
	sent(l2, num, "237611111111")
	_, r2 := complete(l2)
	if get(r2, "account.id") != get(r, "account.id") {
		t.Fatal("same phone opened another account")
	}
	// Claiming with an identity that already has an account explains itself to the page.
	agent := e.must(201, "POST", "/v1/signup", "", obj2{"name": "Agent", "kind": "agent"})
	l3 := start(obj2{"claim_token": claimToken(agent)})
	sent(l3, num, "237611111111")
	if c, _ := complete(l3); c != 409 {
		t.Fatalf("identity moved to another account: %d", c)
	}
	// NON cuts the sessions just opened.
	if !e.svc.InterceptMessage(ctx, wa.Incoming{NumberID: num, Phone: "237611111111", Text: "Non."}) {
		t.Fatal("NON ignored")
	}
	e.must(401, "GET", "/v1/me", key, nil)
	e.must(401, "GET", "/v1/me", get(r2, "api_key.key"), nil)
}

func TestGoogleLogin(t *testing.T) {
	e := setup(t)
	aud := "gid"
	google := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("client_secret") != "gsecret" || r.FormValue("code") != "ok" {
			w.WriteHeader(400)
			return
		}
		c, _ := json.Marshal(obj2{"iss": "https://accounts.google.com", "aud": aud, "sub": "g1", "exp": time.Now().Add(time.Hour).Unix(), "email": "dan@gmail.com", "email_verified": true, "name": "Dan"})
		_ = json.NewEncoder(w).Encode(obj2{"id_token": "e30." + base64.RawURLEncoding.EncodeToString(c) + ".x"})
	}))
	defer google.Close()
	e.svc.Google.TokenURL = google.URL
	flow := func(withCookie bool) url.Values {
		t.Helper()
		jar, _ := cookiejar.New(nil)
		cl := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := cl.Post(e.srv.URL+"/v1/auth/google/start", "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		var s struct{ URL string }
		_ = json.NewDecoder(resp.Body).Decode(&s)
		u, _ := url.Parse(s.URL)
		if !withCookie {
			cl.Jar = nil
		}
		resp, err = cl.Get(e.srv.URL + "/auth/google/callback?code=ok&state=" + u.Query().Get("state"))
		if err != nil {
			t.Fatal(err)
		}
		_, frag, _ := strings.Cut(resp.Header.Get("Location"), "#")
		v, _ := url.ParseQuery(frag)
		return v
	}
	v := flow(true)
	r := e.must(200, "POST", "/v1/auth/complete", "", obj2{"login_id": v.Get("login_id"), "secret": v.Get("secret")})
	if r["status"] != "complete" || get(r, "account.name") != "Dan" {
		t.Fatalf("google: %v %v", v, r)
	}
	// The same Gmail address by code opens the same account.
	if _, m := e.emailLogin("dan@gmail.com", "", ""); get(m, "account.id") != get(r, "account.id") {
		t.Fatal("gmail address opened another account")
	}
	if v := flow(false); v.Get("login_id") != "" {
		t.Fatal("callback accepted without the browser's cookie")
	}
	aud = "someone-else"
	if v := flow(true); v.Get("login_id") != "" {
		t.Fatal("token for another application accepted")
	}
}

func TestMCPWithoutKey(t *testing.T) {
	e := setup(t)
	rpc := func(key, method string, params any) (int, obj2) {
		return e.call("POST", "/mcp", key, obj2{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	}
	if c, _ := rpc("wai_bad", "tools/list", nil); c != 401 {
		t.Fatalf("bad key: %d", c)
	}
	_, list := rpc("", "tools/list", nil)
	tools := list["result"].(map[string]any)["tools"].([]any)
	if tools[0].(map[string]any)["name"] != "create_account" || len(tools) < 5 {
		t.Fatalf("tools: %v", tools)
	}
	text := func(r obj2) string {
		return r["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	}
	_, r := rpc("", "tools/call", obj2{"name": "create_account", "arguments": obj2{"name": "Eve", "connect_number": true}})
	var acc obj2
	if err := json.Unmarshal([]byte(text(r)), &acc); err != nil || get(acc, "api_key.key") == "" || get(acc, "pairing.pair_url") == "" {
		t.Fatalf("create_account: %v", r)
	}
	key := get(acc, "api_key.key")
	name := tools[1].(map[string]any)["name"].(string)
	for _, n := range []string{name, "list_numbers"} {
		_, no := rpc("", "tools/call", obj2{"name": n, "arguments": obj2{}})
		if no["result"].(map[string]any)["isError"] != true {
			t.Fatalf("%s worked without a key", n)
		}
	}
	if _, ok := rpc("", "tools/call", obj2{"name": "list_numbers", "arguments": obj2{"api_key": key}}); !strings.Contains(text(ok), "Eve") {
		t.Fatalf("api_key argument: %v", ok)
	}
	if _, ok := rpc(key, "tools/call", obj2{"name": "list_numbers", "arguments": obj2{}}); !strings.Contains(text(ok), "Eve") {
		t.Fatalf("bearer: %v", ok)
	}
}

func TestPrune(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	mk := func() (id, key string) {
		r := e.must(201, "POST", "/v1/signup", "", obj2{"name": "x"})
		return get(r, "account.id"), get(r, "api_key.key")
	}
	gone, _ := mk()
	used, usedKey := mk()
	fresh, _ := mk()
	_, _ = e.svc.DB.Pool.Exec(ctx, `UPDATE wai_accounts SET created_at=now()-interval '8 days' WHERE id<>$1`, fresh)
	e.must(200, "GET", "/v1/me", usedKey, nil)
	time.Sleep(300 * time.Millisecond) // last_used_at may be written in the background
	if _, err := e.svc.DB.PruneAuth(ctx); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{gone: false, used: true, fresh: true, "acc_admin": true} {
		if _, err := e.svc.DB.GetAccount(ctx, id); (err == nil) != want {
			t.Errorf("account %s kept=%v, want %v", id, err == nil, want)
		}
	}
}

func TestHomeAndClientIP(t *testing.T) {
	for _, c := range []struct{ xff, cf, want string }{
		{"", "", "192.0.2.1"},
		{"1.1.1.1, 203.0.113.9", "", "203.0.113.9"},
		{"203.0.113.9", "8.8.8.8", "203.0.113.9"}, // not from Cloudflare: header ignored
		{"9.9.9.9, 172.67.1.1", "198.51.100.4", "198.51.100.4"},
		{"172.67.1.1", "2001:db8:1:2:3::1", "2001:db8:1:2::"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if c.cf != "" {
			r.Header.Set("CF-Connecting-IP", c.cf)
		}
		if got := clientIP(r); got != c.want {
			t.Errorf("clientIP(%q, %q) = %s, want %s", c.xff, c.cf, got, c.want)
		}
	}
	if got := logPath("/v1/claims/clm_abc"); got != "/v1/claims/***" {
		t.Error(got)
	}
}
