package app

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/skip2/go-qrcode"

	"wa-interface/internal/db"
	"wa-interface/internal/secure"
	"wa-interface/internal/wa"
)

// Sign-in without passwords. Every method creates a login {id, secret}; once the person has proved
// an identity (WhatsApp number, email address, Google account) the login is confirmed, and whoever
// holds the secret exchanges it once for a dashboard key.

const (
	loginTTL        = 10 * time.Minute
	sessionTTL      = 30 * 24 * time.Hour
	maxCodeAttempts = 5
	loginNumberKey  = "login_number_id"
	// No 0/O/1/I/L: the code may have to be typed by hand.
	codeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
)

var loginCodeRe = regexp.MustCompile(`(?i)\bWAI-([A-Z2-9]{8})\b`)

func randomFrom(alphabet string, n int) string {
	b := make([]byte, n)
	for i := range b {
		v, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			panic(err)
		}
		b[i] = alphabet[v.Int64()]
	}
	return string(b)
}

type AuthMethods struct {
	WhatsApp   bool `json:"whatsapp"`
	Email      bool `json:"email"`
	Google     bool `json:"google"`
	OpenSignup bool `json:"open_signup"`
}

func (s *Service) AuthMethods(ctx context.Context) *AuthMethods {
	return &AuthMethods{WhatsApp: s.loginNumber(ctx) != nil, Email: s.Cfg.SMTPHost != "" && s.Cfg.SMTPFrom != "",
		Google: s.Cfg.GoogleClientID != "" && s.Cfg.GoogleClientSecret != "", OpenSignup: s.Cfg.OpenSignup}
}

type StartLoginInput struct {
	Email      string `json:"email,omitempty"`
	ClaimToken string `json:"claim_token,omitempty"` // become the owner of an existing account
}

type LoginHandle struct {
	LoginID   string    `json:"login_id"`
	Secret    string    `json:"secret"`
	ExpiresAt time.Time `json:"expires_at"`
}

type LoginResult struct {
	Status  string         `json:"status"` // pending | complete
	Account *db.Account    `json:"account,omitempty"`
	APIKey  *KeyWithSecret `json:"api_key,omitempty"`
	IsNew   bool           `json:"is_new,omitempty"`
}

func (s *Service) canLink(p *Principal) error {
	if err := p.need(ScopeManage); err != nil {
		return err
	}
	if p.Restricted() {
		return Forbidden("this API key is limited to specific numbers and cannot change who owns the account")
	}
	return nil
}

// startLogin stores a sign-in attempt. p is set when a signed-in owner adds another way to sign in.
func (s *Service) startLogin(ctx context.Context, ip string, p *Principal, claimToken, method string, code, subject *string) (*LoginHandle, error) {
	if !s.allow("login:"+ip, 20*time.Second, 20) {
		return nil, rateLimited("sign-in attempts")
	}
	l := &db.Login{ID: secure.NewID("lgn"), Method: method, Subject: subject, ExpiresAt: time.Now().Add(loginTTL).UTC()}
	switch {
	case p != nil:
		if err := s.canLink(p); err != nil {
			return nil, err
		}
		l.LinkAccountID = &p.Account.ID
	case claimToken != "":
		ch := secure.Hash(claimToken)
		a, err := s.DB.GetAccountByClaim(ctx, ch)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return nil, NotFound("claim link (expired or already used)")
			}
			return nil, err
		}
		l.LinkAccountID, l.ClaimHash = &a.ID, &ch
	}
	secret := secure.RandomString(40)
	l.SecretHash = secure.Hash(secret)
	if code != nil {
		h := secure.Hash(*code)
		if method == "email" { // short code: bind it to this login
			h = secure.Hash(l.ID + ":" + *code)
		}
		l.CodeHash = &h
	}
	if err := s.DB.CreateLogin(ctx, l); err != nil {
		return nil, err
	}
	return &LoginHandle{LoginID: l.ID, Secret: secret, ExpiresAt: l.ExpiresAt}, nil
}

// confirm attaches a proven identity to an account (existing, claimed or new) and confirms the login.
// extra identities are linked too when a new link is made and they are still free.
func (s *Service) confirm(ctx context.Context, l *db.Login, name string, id *db.Identity, extra ...*db.Identity) error {
	accountID, isNew, created, err := s.resolve(ctx, l.LinkAccountID, l.ClaimHash, name, id, extra)
	if err != nil {
		_ = s.DB.FailLogin(ctx, l.ID, AsError(err).Message)
		return err
	}
	return s.DB.ConfirmLogin(ctx, l.ID, accountID, isNew, created)
}

func (s *Service) resolve(ctx context.Context, link, claimHash *string, name string, id *db.Identity, extra []*db.Identity) (accountID string, isNew, created bool, err error) {
	known := func() (string, bool, bool, error) {
		acc, err := s.DB.IdentityAccount(ctx, id.Provider, id.Subject)
		if err == nil && link != nil && acc != *link {
			return "", false, false, newErr(409, "identity_in_use", "%s already belongs to another account. Sign in to it from the home page instead, and create an API key there for your agent.", id.Display)
		}
		return acc, false, false, err
	}
	if acc, n, c, err := known(); !errors.Is(err, db.ErrNotFound) {
		return acc, n, c, err
	}
	ids := []*db.Identity{id}
	for _, x := range extra {
		acc, err := s.DB.IdentityAccount(ctx, x.Provider, x.Subject)
		switch {
		case errors.Is(err, db.ErrNotFound):
			ids = append(ids, x)
		case err != nil:
			return "", false, false, err
		case link == nil:
			link = &acc // e.g. Google sign-in with an address already verified by email code
		}
	}
	var create *db.Account
	if link == nil {
		if !s.Cfg.OpenSignup {
			return "", false, false, Forbidden("no account uses %s, and signup is closed on this server", id.Display)
		}
		if name = strings.TrimSpace(name); name == "" {
			name = id.Display
		}
		if r := []rune(name); len(r) > 100 {
			name = string(r[:100])
		}
		create = &db.Account{ID: secure.NewID("acc"), Name: name, Kind: "human", Origin: "open"}
		link = &create.ID
	}
	err = s.DB.AddIdentities(ctx, *link, create, claimHash, ids...)
	if errors.Is(err, db.ErrClaimed) {
		return "", false, false, newErr(409, "already_claimed", "someone else has already used this claim link")
	}
	if errors.Is(err, db.ErrTaken) { // signed up twice at the same moment
		return known()
	}
	return *link, create != nil, true, err
}

// CompleteLogin exchanges a confirmed login for a dashboard key, once. Poll it while pending.
func (s *Service) CompleteLogin(ctx context.Context, id, secret string) (*LoginResult, error) {
	h := secure.Hash(secret)
	l, err := s.DB.ConsumeLogin(ctx, id, h)
	if errors.Is(err, db.ErrNotFound) {
		l, err = s.DB.GetLogin(ctx, id, h)
		switch {
		case errors.Is(err, db.ErrNotFound) || (err == nil && l.ConsumedAt != nil):
			return nil, newErr(410, "login_expired", "this sign-in has expired or was already used, start again")
		case err != nil:
			return nil, err
		case l.Error != nil:
			return nil, newErr(409, "login_failed", "%s", *l.Error)
		}
		return &LoginResult{Status: "pending"}, nil
	}
	if err != nil {
		return nil, err
	}
	acc, err := s.DB.GetAccount(ctx, *l.AccountID)
	if err != nil {
		return nil, err
	}
	raw, prefix := secure.NewAPIKey()
	exp := time.Now().Add(sessionTTL).UTC()
	k := &db.APIKey{ID: secure.NewID("key"), AccountID: acc.ID, Name: "Session (" + l.Method + ")", Prefix: prefix, Scopes: AllScopes, ExpiresAt: &exp, IsSession: true}
	if err := s.DB.CreateAPIKey(ctx, k, secure.Hash(raw)); err != nil {
		return nil, err
	}
	return &LoginResult{Status: "complete", Account: acc, APIKey: &KeyWithSecret{APIKey: k, Key: raw}, IsNew: l.IsNew}, nil
}

// ---------- WhatsApp ----------

// loginNumber returns the number people write to in order to sign in, if it is online.
func (s *Service) loginNumber(ctx context.Context) *db.Number {
	id, err := s.DB.GetSetting(ctx, loginNumberKey)
	if err != nil || id == "" || !s.online(id) {
		return nil
	}
	n, err := s.DB.GetNumber(ctx, id)
	if err != nil || n.Phone == nil {
		return nil
	}
	return n
}

type WhatsAppLogin struct {
	*LoginHandle
	Code    string `json:"code"`
	Phone   string `json:"phone"`
	Message string `json:"message"`
	Link    string `json:"link"`     // https://wa.me/... with the message pre-filled
	QRImage string `json:"qr_image"` // the same link, to scan with the phone's camera
}

func whatsAppLogin(h *LoginHandle, phone, code string) (*WhatsAppLogin, error) {
	msg := "Connexion à wa-interface : WAI-" + code + "\n\nN'envoyez ce message que si vous venez vous-même de demander à vous connecter."
	link := "https://wa.me/" + phone + "?text=" + strings.ReplaceAll(url.QueryEscape(msg), "+", "%20")
	png, err := qrcode.Encode(link, qrcode.Medium, 360)
	if err != nil {
		return nil, err
	}
	return &WhatsAppLogin{LoginHandle: h, Code: "WAI-" + code, Phone: phone, Message: msg, Link: link,
		QRImage: "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)}, nil
}

func (s *Service) StartWhatsAppLogin(ctx context.Context, ip string, p *Principal, in *StartLoginInput) (*WhatsAppLogin, error) {
	n := s.loginNumber(ctx)
	if n == nil {
		return nil, newErr(503, "method_unavailable", "WhatsApp sign-in is not available right now")
	}
	code := randomFrom(codeAlphabet, 8)
	h, err := s.startLogin(ctx, ip, p, in.ClaimToken, "whatsapp", &code, nil)
	if err != nil {
		return nil, err
	}
	return whatsAppLogin(h, *n.Phone, code)
}

// InterceptMessage consumes sign-in messages sent to the login number.
func (s *Service) InterceptMessage(ctx context.Context, in wa.Incoming) bool {
	m := loginCodeRe.FindStringSubmatch(in.Text)
	word := strings.ToUpper(strings.Trim(in.Text, " .!\n"))
	cancel := word == "NON" || word == "NO"
	if m == nil && !cancel {
		return false
	}
	if id, err := s.DB.GetSetting(ctx, loginNumberKey); err != nil || id != in.NumberID {
		return false
	}
	reply := ""
	if cancel {
		n, err := s.DB.CancelRecentLogins(ctx, "whatsapp", in.Phone)
		if err != nil {
			slog.Error("cancel logins", "err", err)
			return false
		}
		if n == 0 {
			return false
		}
		reply = "C'est annulé : les connexions de la dernière heure avec ce numéro ont été coupées."
	} else {
		reply = s.confirmWhatsApp(ctx, in, strings.ToUpper(m[1]))
	}
	go func() { // never send from inside WhatsApp's event handler
		rctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if _, err := s.WA.Send(rctx, in.NumberID, &wa.SendRequest{To: in.Phone, Text: reply}); err != nil {
			slog.Warn("login reply", "err", err)
		}
	}()
	return true
}

func (s *Service) confirmWhatsApp(ctx context.Context, in wa.Incoming, code string) string {
	l, err := s.DB.TakeLoginByCode(ctx, "whatsapp", secure.Hash(code), in.Phone)
	if errors.Is(err, db.ErrNotFound) {
		return "Ce code a expiré ou a déjà servi. Recommencez depuis " + s.Cfg.PublicURL
	}
	if err == nil {
		err = s.confirm(ctx, l, in.Name, &db.Identity{Provider: "whatsapp", Subject: in.Phone, Display: "+" + in.Phone})
	}
	if err != nil {
		e := AsError(err)
		if e.Status >= 500 {
			slog.Error("whatsapp login", "err", err)
			return "La connexion a échoué, réessayez dans un instant."
		}
		return e.Message
	}
	return "✅ Vous êtes connecté à wa-interface. Revenez à la page ouverte.\n\nCe n'était pas vous ? Répondez NON pour couper cet accès."
}

// SetLoginNumber chooses the number used for WhatsApp sign-in ("" turns it off).
func (s *Service) SetLoginNumber(ctx context.Context, p *Principal, id string) error {
	if err := s.requireAdmin(p); err != nil {
		return err
	}
	if id != "" {
		n, err := s.number(ctx, p, id)
		if err != nil {
			return err
		}
		if n.AccountID != p.Account.ID {
			return BadRequest("the sign-in number must belong to the administrator account")
		}
	}
	return s.DB.SetSetting(ctx, loginNumberKey, id)
}

func (s *Service) LoginNumberID(ctx context.Context, p *Principal) (string, error) {
	if err := s.requireAdmin(p); err != nil {
		return "", err
	}
	id, err := s.DB.GetSetting(ctx, loginNumberKey)
	if errors.Is(err, db.ErrNotFound) {
		return "", nil
	}
	return id, err
}

// ---------- Email ----------

func normalizeEmail(v string) (string, error) {
	v = strings.ToLower(strings.TrimSpace(v))
	a, err := mail.ParseAddress(v)
	if err != nil || a.Address != v || len(v) > 254 || strings.ContainsAny(v, "\r\n") {
		return "", BadRequest("'email' is not a valid address")
	}
	return v, nil
}

func (s *Service) StartEmailLogin(ctx context.Context, ip string, p *Principal, in *StartLoginInput) (*LoginHandle, error) {
	if !s.AuthMethods(ctx).Email {
		return nil, newErr(503, "method_unavailable", "email sign-in is not configured on this server")
	}
	email, err := normalizeEmail(in.Email)
	if err != nil {
		return nil, err
	}
	if !s.allow("email:"+email, 5*time.Minute, 3) || !s.allow("email-ip:"+ip, time.Minute, 10) {
		return nil, rateLimited("codes requested")
	}
	code := randomFrom("0123456789", 6)
	h, err := s.startLogin(ctx, ip, p, in.ClaimToken, "email", &code, &email)
	if err != nil {
		return nil, err
	}
	body := fmt.Sprintf("Votre code de connexion à wa-interface : %s\n\nIl est valable 10 minutes. Si vous n'avez rien demandé, ignorez ce message.\n", code)
	if err := s.sendMail(email, code+" est votre code wa-interface", body); err != nil {
		slog.Error("send login email", "err", err)
		return nil, newErr(502, "email_failed", "the email could not be sent, try again or use another method")
	}
	return h, nil
}

func (s *Service) VerifyEmailLogin(ctx context.Context, id, secret, code string) (*LoginResult, error) {
	l, err := s.DB.TryLoginCode(ctx, id, secure.Hash(secret), maxCodeAttempts)
	if errors.Is(err, db.ErrNotFound) {
		return nil, newErr(410, "login_expired", "this code has expired or was tried too many times, ask for a new one")
	}
	if err != nil {
		return nil, err
	}
	if l.Method != "email" || l.CodeHash == nil || !secure.Equal(*l.CodeHash, secure.Hash(l.ID+":"+strings.TrimSpace(code))) {
		return nil, newErr(400, "wrong_code", "wrong code")
	}
	name, _, _ := strings.Cut(*l.Subject, "@")
	if err := s.confirm(ctx, l, name, &db.Identity{Provider: "email", Subject: *l.Subject, Display: *l.Subject}); err != nil {
		return nil, err
	}
	return s.CompleteLogin(ctx, id, secret)
}

// ---------- Google ----------

type GoogleEndpoints struct{ AuthURL, TokenURL string }

var defaultGoogle = GoogleEndpoints{"https://accounts.google.com/o/oauth2/v2/auth", "https://oauth2.googleapis.com/token"}

func (s *Service) googleRedirect() string { return s.Cfg.PublicURL + "/auth/google/callback" }

// StartGoogleLogin returns the Google consent URL. The caller must keep the handle in a cookie so
// that only the browser that started can finish.
func (s *Service) StartGoogleLogin(ctx context.Context, ip string, p *Principal, in *StartLoginInput) (*LoginHandle, string, error) {
	if !s.AuthMethods(ctx).Google {
		return nil, "", newErr(503, "method_unavailable", "Google sign-in is not configured on this server")
	}
	h, err := s.startLogin(ctx, ip, p, in.ClaimToken, "google", nil, nil)
	if err != nil {
		return nil, "", err
	}
	q := url.Values{"client_id": {s.Cfg.GoogleClientID}, "redirect_uri": {s.googleRedirect()}, "response_type": {"code"},
		"scope": {"openid email profile"}, "state": {h.LoginID}, "prompt": {"select_account"}}
	return h, s.Google.AuthURL + "?" + q.Encode(), nil
}

// FinishGoogleLogin checks the authorization code and confirms the login.
func (s *Service) FinishGoogleLogin(ctx context.Context, id, secret, code string) error {
	l, err := s.DB.GetLogin(ctx, id, secure.Hash(secret))
	if err != nil || l.Method != "google" || l.ConfirmedAt != nil {
		return newErr(410, "login_expired", "this sign-in has expired, start again")
	}
	c, err := s.googleClaims(ctx, code)
	if err != nil {
		slog.Error("google login", "err", err)
		return newErr(502, "google_failed", "Google sign-in failed, try again")
	}
	display, email := c.Email, strings.ToLower(c.Email)
	if display == "" {
		display = "Google"
	}
	// Google is authoritative only for Gmail and Workspace addresses; others may have changed hands.
	var extra []*db.Identity
	if c.EmailVerified && email != "" && (strings.HasSuffix(email, "@gmail.com") || c.HD != "") {
		extra = append(extra, &db.Identity{Provider: "email", Subject: email, Display: email})
	}
	return s.confirm(ctx, l, c.Name, &db.Identity{Provider: "google", Subject: c.Sub, Display: display}, extra...)
}

type googleClaims struct {
	Iss           string `json:"iss"`
	Aud           string `json:"aud"`
	Sub           string `json:"sub"`
	Exp           int64  `json:"exp"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	Name          string `json:"name"`
	HD            string `json:"hd"`
}

// googleClaims trades the code for an ID token. The token comes straight from Google over TLS, so
// (per OpenID Connect Core 3.1.3.7) its signature does not need to be checked again.
func (s *Service) googleClaims(ctx context.Context, code string) (*googleClaims, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	form := url.Values{"code": {code}, "client_id": {s.Cfg.GoogleClientID}, "client_secret": {s.Cfg.GoogleClientSecret},
		"redirect_uri": {s.googleRedirect()}, "grant_type": {"authorization_code"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Google.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var tok struct {
		IDToken string `json:"id_token"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.IDToken == "" {
		return nil, fmt.Errorf("token endpoint: HTTP %d %s", resp.StatusCode, tok.Error)
	}
	parts := strings.Split(tok.IDToken, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed id_token")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	c := &googleClaims{}
	if err := json.Unmarshal(raw, c); err != nil {
		return nil, err
	}
	if c.Aud != s.Cfg.GoogleClientID || (c.Iss != "https://accounts.google.com" && c.Iss != "accounts.google.com") || c.Sub == "" || time.Now().Unix() > c.Exp {
		return nil, errors.New("id_token not valid for this application")
	}
	return c, nil
}
