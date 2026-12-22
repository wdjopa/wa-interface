package app

import (
	"context"
	"encoding/base64"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/skip2/go-qrcode"
	"golang.org/x/time/rate"

	"wa-interface/internal/config"
	"wa-interface/internal/db"
	"wa-interface/internal/events"
	"wa-interface/internal/secure"
	"wa-interface/internal/wa"
)

const (
	ScopeRead   = "read"
	ScopeSend   = "send"
	ScopeManage = "manage"
)

var AllScopes = []string{ScopeRead, ScopeSend, ScopeManage}

var EventTypes = []string{
	"message.received", "message.sent", "message.status", "message.reaction", "message.edited", "message.deleted",
	"number.paired", "number.connected", "number.disconnected", "number.logged_out", "number.banned",
	"number.pairing_expired", "number.pairing_failed", "webhook.test",
}

type Service struct {
	DB  *db.DB
	WA  *wa.Manager
	Bus *events.Bus
	Cfg *config.Config

	Google GoogleEndpoints
	online func(numberID string) bool

	limitMu sync.Mutex
	limits  map[string]*rate.Limiter
}

func New(d *db.DB, m *wa.Manager, bus *events.Bus, cfg *config.Config) *Service {
	return &Service{DB: d, WA: m, Bus: bus, Cfg: cfg, Google: defaultGoogle, online: m.IsOnline, limits: map[string]*rate.Limiter{}}
}

// ---------- Principal & permissions ----------

type Principal struct {
	Account *db.Account
	Key     *db.APIKey
}

func (p *Principal) Has(scope string) bool { return slices.Contains(p.Key.Scopes, scope) }
func (p *Principal) IsAdmin() bool         { return p.Account.IsAdmin }
func (p *Principal) Restricted() bool      { return p.Key.NumberIDs != nil }

func (p *Principal) need(scope string) error {
	if !p.Has(scope) {
		return Forbidden("this API key lacks the %q scope", scope)
	}
	return nil
}

func (p *Principal) canNumber(n *db.Number) bool {
	if p.IsAdmin() && !p.Restricted() {
		return true
	}
	if n.AccountID != p.Account.ID && !p.IsAdmin() {
		return false
	}
	return !p.Restricted() || slices.Contains(p.Key.NumberIDs, n.ID)
}

func (s *Service) Authenticate(ctx context.Context, raw string) (*Principal, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, Unauthorized("missing API key: send 'Authorization: Bearer <key>'. No key yet? Create an account with POST " + s.Cfg.PublicURL + "/v1/signup (guide: " + s.Cfg.PublicURL + "/llms.txt)")
	}
	k, a, err := s.DB.GetAPIKeyByHash(ctx, secure.Hash(raw))
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, Unauthorized("invalid or revoked API key")
		}
		return nil, err
	}
	go s.DB.TouchAPIKey(context.Background(), k.ID)
	return &Principal{Account: a, Key: k}, nil
}

// BootstrapAdmin makes WAI_ADMIN_KEY usable as an admin key.
func (s *Service) BootstrapAdmin(ctx context.Context) error {
	if s.Cfg.AdminKey == "" {
		return nil
	}
	prefix := s.Cfg.AdminKey
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	return s.DB.EnsureAdmin(ctx, secure.Hash(s.Cfg.AdminKey), prefix)
}

// ---------- Signup & account ----------

type KeyWithSecret struct {
	*db.APIKey
	Key string `json:"key"`
}

type MeResult struct {
	Account *db.Account `json:"account"`
	Key     *db.APIKey  `json:"key"`
	// Identities the owner can sign in with. Empty: nobody has claimed the account yet.
	Identities []*db.Identity `json:"identities"`
}

func (s *Service) Me(ctx context.Context, p *Principal) (*MeResult, error) {
	ids, err := s.DB.ListIdentities(ctx, p.Account.ID)
	if err != nil {
		return nil, err
	}
	return &MeResult{Account: p.Account, Key: p.Key, Identities: ids}, nil
}

func (s *Service) UpdateMe(ctx context.Context, p *Principal, name string) (*db.Account, error) {
	if err := p.need(ScopeManage); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 100 {
		return nil, BadRequest("'name' is required (max 100 characters)")
	}
	if err := s.DB.UpdateAccountName(ctx, p.Account.ID, name); err != nil {
		return nil, err
	}
	p.Account.Name = name
	return p.Account, nil
}

// ---------- API keys ----------

type KeyInput struct {
	Name      string   `json:"name"`
	Scopes    []string `json:"scopes,omitempty"`
	NumberIDs []string `json:"number_ids,omitempty"`
}

func (s *Service) createKey(ctx context.Context, accountID, name string, scopes, numberIDs []string) (*KeyWithSecret, error) {
	raw, prefix := secure.NewAPIKey()
	k := &db.APIKey{ID: secure.NewID("key"), AccountID: accountID, Name: name, Prefix: prefix, Scopes: scopes, NumberIDs: numberIDs}
	if err := s.DB.CreateAPIKey(ctx, k, secure.Hash(raw)); err != nil {
		return nil, err
	}
	return &KeyWithSecret{APIKey: k, Key: raw}, nil
}

func (s *Service) ListKeys(ctx context.Context, p *Principal) ([]*db.APIKey, error) {
	if err := p.need(ScopeManage); err != nil {
		return nil, err
	}
	return s.DB.ListAPIKeys(ctx, p.Account.ID)
}

func (s *Service) CreateKey(ctx context.Context, p *Principal, in *KeyInput) (*KeyWithSecret, error) {
	if err := p.need(ScopeManage); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Name) == "" {
		in.Name = "key"
	}
	if len(in.Scopes) == 0 {
		in.Scopes = slices.Clone(p.Key.Scopes)
	}
	for _, sc := range in.Scopes {
		if !slices.Contains(AllScopes, sc) {
			return nil, BadRequest("unknown scope %q (use read, send, manage)", sc)
		}
		if !p.Has(sc) {
			return nil, Forbidden("cannot grant scope %q that your own key does not have", sc)
		}
	}
	var numberIDs []string
	if len(in.NumberIDs) > 0 {
		for _, id := range in.NumberIDs {
			n, err := s.DB.GetNumber(ctx, id)
			if err != nil || n.AccountID != p.Account.ID || !p.canNumber(n) {
				return nil, BadRequest("number %q not found in your account", id)
			}
		}
		numberIDs = in.NumberIDs
	} else if p.Restricted() {
		numberIDs = slices.Clone(p.Key.NumberIDs)
	}
	return s.createKey(ctx, p.Account.ID, strings.TrimSpace(in.Name), in.Scopes, numberIDs)
}

func (s *Service) RevokeKey(ctx context.Context, p *Principal, id string) error {
	if err := p.need(ScopeManage); err != nil {
		return err
	}
	if err := s.DB.RevokeAPIKey(ctx, p.Account.ID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return NotFound("api key")
		}
		return err
	}
	return nil
}

// ---------- Numbers ----------

type NumberView struct {
	*db.Number
	Online bool `json:"online"`
}

type Pairing struct {
	PairURL   string    `json:"pair_url"`
	QRURL     string    `json:"qr_url"`         // PNG of the current QR code (changes every ~20 s)
	Code      string    `json:"code,omitempty"` // to type on the phone instead of scanning
	ExpiresAt time.Time `json:"expires_at"`
	Hint      string    `json:"hint"`
}

func (s *Service) view(n *db.Number) *NumberView {
	return &NumberView{Number: n, Online: s.WA.IsOnline(n.ID)}
}

func (s *Service) number(ctx context.Context, p *Principal, id string) (*db.Number, error) {
	n, err := s.DB.GetNumber(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, NotFound("number")
		}
		return nil, err
	}
	if !p.canNumber(n) {
		return nil, NotFound("number")
	}
	return n, nil
}

func (s *Service) ListNumbers(ctx context.Context, p *Principal, all bool) ([]*NumberView, error) {
	if err := p.need(ScopeRead); err != nil {
		return nil, err
	}
	var list []*db.Number
	var err error
	if all && p.IsAdmin() && !p.Restricted() {
		list, err = s.DB.ListAllNumbers(ctx)
	} else {
		list, err = s.DB.ListNumbers(ctx, p.Account.ID)
	}
	if err != nil {
		return nil, err
	}
	out := []*NumberView{}
	for _, n := range list {
		if p.canNumber(n) {
			out = append(out, s.view(n))
		}
	}
	return out, nil
}

func (s *Service) GetNumber(ctx context.Context, p *Principal, id string) (*NumberView, error) {
	if err := p.need(ScopeRead); err != nil {
		return nil, err
	}
	n, err := s.number(ctx, p, id)
	if err != nil {
		return nil, err
	}
	return s.view(n), nil
}

type NumberInput struct {
	Label         *string `json:"label,omitempty"`
	RatePerMinute *int    `json:"rate_per_minute,omitempty"`
	Phone         string  `json:"phone,omitempty"` // creation only: also return a code to type on this phone
}

type CreateNumberResult struct {
	Number  *NumberView `json:"number"`
	Pairing *Pairing    `json:"pairing"`
}

func (s *Service) CreateNumber(ctx context.Context, p *Principal, in *NumberInput) (*CreateNumberResult, error) {
	if err := p.need(ScopeManage); err != nil {
		return nil, err
	}
	if p.Restricted() {
		return nil, Forbidden("this API key is limited to specific numbers and cannot add new ones")
	}
	n := &db.Number{ID: secure.NewID("num"), AccountID: p.Account.ID, RatePerMinute: s.Cfg.DefaultRatePerMinute}
	if in.Label != nil {
		n.Label = strings.TrimSpace(*in.Label)
	}
	if in.RatePerMinute != nil {
		if *in.RatePerMinute < 1 || *in.RatePerMinute > 120 {
			return nil, BadRequest("rate_per_minute must be between 1 and 120")
		}
		n.RatePerMinute = *in.RatePerMinute
	}
	if err := s.checkNumberQuota(ctx, p.Account); err != nil {
		return nil, err
	}
	if err := s.DB.CreateNumber(ctx, n); err != nil {
		return nil, err
	}
	pairing, err := s.startPairing(ctx, n)
	if err != nil {
		return nil, err
	}
	if in.Phone != "" {
		if pairing.Code, err = s.pairCode(ctx, n, in.Phone); err != nil {
			// The link still works: say why there is no code instead of failing.
			pairing.Hint += " (No code for this phone: " + AsError(err).Message + ")"
		}
	}
	n, _ = s.DB.GetNumber(ctx, n.ID)
	return &CreateNumberResult{Number: s.view(n), Pairing: pairing}, nil
}

func (s *Service) startPairing(ctx context.Context, n *db.Number) (*Pairing, error) {
	if err := s.WA.StartPairing(ctx, n); err != nil {
		return nil, err
	}
	token := secure.NewPairToken()
	exp := time.Now().Add(time.Duration(s.Cfg.PairTokenTTLMinutes) * time.Minute).UTC()
	if err := s.DB.SetPairToken(ctx, n.ID, secure.Hash(token), exp); err != nil {
		return nil, err
	}
	return &Pairing{PairURL: s.Cfg.PublicURL + "/pair/" + token, QRURL: s.Cfg.PublicURL + "/pair/" + token + "/qr.png", ExpiresAt: exp,
		Hint: "Open pair_url on a computer and scan the QR code with the phone (WhatsApp > Settings > Linked devices > Link a device), or enter the phone number on that page to get a code to type instead. Anyone with this link can link a phone to this number record until it expires: share it only with the phone's owner."}, nil
}

func (s *Service) StartPairing(ctx context.Context, p *Principal, id string) (*Pairing, error) {
	if err := p.need(ScopeManage); err != nil {
		return nil, err
	}
	n, err := s.number(ctx, p, id)
	if err != nil {
		return nil, err
	}
	return s.startPairing(ctx, n)
}

type QRResult struct {
	Status  string  `json:"status"`
	QR      string  `json:"qr,omitempty"`
	QRImage string  `json:"qr_image,omitempty"` // data:image/png;base64,...
	Phone   *string `json:"phone,omitempty"`
}

func (s *Service) qrResult(n *db.Number) *QRResult {
	r := &QRResult{Status: n.Status, Phone: n.Phone}
	if qr, pairing := s.WA.PairingState(n.ID); pairing && qr != "" {
		r.QR = qr
		if png, err := qrcode.Encode(qr, qrcode.Medium, 320); err == nil {
			r.QRImage = "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
		}
	}
	return r
}

func (s *Service) QR(ctx context.Context, p *Principal, id string) (*QRResult, error) {
	if err := p.need(ScopeManage); err != nil {
		return nil, err
	}
	n, err := s.number(ctx, p, id)
	if err != nil {
		return nil, err
	}
	return s.qrResult(n), nil
}

func (s *Service) PairCode(ctx context.Context, p *Principal, id, phone string) (string, error) {
	if err := p.need(ScopeManage); err != nil {
		return "", err
	}
	n, err := s.number(ctx, p, id)
	if err != nil {
		return "", err
	}
	return s.pairCode(ctx, n, phone)
}

func (s *Service) pairCode(ctx context.Context, n *db.Number, phone string) (string, error) {
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, phone)
	if len(digits) < 7 {
		return "", BadRequest("'phone' must be the full international number of the phone to link, e.g. +237699000000")
	}
	return s.WA.PairCode(ctx, n.ID, digits)
}

func (s *Service) UpdateNumber(ctx context.Context, p *Principal, id string, in *NumberInput) (*NumberView, error) {
	if err := p.need(ScopeManage); err != nil {
		return nil, err
	}
	n, err := s.number(ctx, p, id)
	if err != nil {
		return nil, err
	}
	if in.RatePerMinute != nil && (*in.RatePerMinute < 1 || *in.RatePerMinute > 120) {
		return nil, BadRequest("rate_per_minute must be between 1 and 120")
	}
	if in.Label != nil {
		l := strings.TrimSpace(*in.Label)
		in.Label = &l
	}
	if err := s.DB.UpdateNumberSettings(ctx, n.ID, in.Label, in.RatePerMinute); err != nil {
		return nil, err
	}
	if in.RatePerMinute != nil {
		s.WA.SetRate(n.ID, *in.RatePerMinute)
	}
	n, err = s.DB.GetNumber(ctx, n.ID)
	if err != nil {
		return nil, err
	}
	return s.view(n), nil
}

func (s *Service) Logout(ctx context.Context, p *Principal, id string) (*NumberView, error) {
	if err := p.need(ScopeManage); err != nil {
		return nil, err
	}
	n, err := s.number(ctx, p, id)
	if err != nil {
		return nil, err
	}
	_ = s.WA.Logout(ctx, n.ID)
	_ = s.DB.ClearNumberDevice(ctx, n.ID)
	_, _ = s.DB.SetNumberStatus(ctx, n.ID, wa.StatusLoggedOut, nil)
	n, _ = s.DB.GetNumber(ctx, n.ID)
	return s.view(n), nil
}

func (s *Service) Reconnect(ctx context.Context, p *Principal, id string) (*NumberView, error) {
	if err := p.need(ScopeManage); err != nil {
		return nil, err
	}
	n, err := s.number(ctx, p, id)
	if err != nil {
		return nil, err
	}
	if err := s.WA.Reconnect(ctx, n); err != nil {
		return nil, err
	}
	return s.view(n), nil
}

func (s *Service) DeleteNumber(ctx context.Context, p *Principal, id string) error {
	if err := p.need(ScopeManage); err != nil {
		return err
	}
	n, err := s.number(ctx, p, id)
	if err != nil {
		return err
	}
	_ = s.WA.Logout(ctx, n.ID)
	return s.DB.DeleteNumber(ctx, n.ID)
}

// ---------- Messaging ----------

func (s *Service) Send(ctx context.Context, p *Principal, id string, req *wa.SendRequest) (*db.Message, error) {
	if err := p.need(ScopeSend); err != nil {
		return nil, err
	}
	n, err := s.number(ctx, p, id)
	if err != nil {
		return nil, err
	}
	return s.WA.Send(ctx, n.ID, req)
}

func (s *Service) ListMessages(ctx context.Context, p *Principal, id string, f db.MessageFilter) ([]*db.Message, error) {
	if err := p.need(ScopeRead); err != nil {
		return nil, err
	}
	n, err := s.number(ctx, p, id)
	if err != nil {
		return nil, err
	}
	f.NumberID = n.ID
	if f.Chat != "" && !strings.Contains(f.Chat, "@") {
		f.Chat = strings.TrimLeft(f.Chat, "+") + "@s.whatsapp.net"
	}
	list, err := s.DB.ListMessages(ctx, f)
	if err != nil {
		return nil, err
	}
	for _, m := range list {
		s.WA.Decorate(m)
	}
	return list, nil
}

func (s *Service) GetMessage(ctx context.Context, p *Principal, id, msgID string) (*db.Message, error) {
	if err := p.need(ScopeRead); err != nil {
		return nil, err
	}
	n, err := s.number(ctx, p, id)
	if err != nil {
		return nil, err
	}
	m, err := s.DB.GetMessage(ctx, n.ID, msgID, false)
	if err != nil {
		return nil, NotFound("message")
	}
	return s.WA.Decorate(m), nil
}

func (s *Service) Media(ctx context.Context, p *Principal, id, msgID string) ([]byte, string, string, error) {
	if err := p.need(ScopeRead); err != nil {
		return nil, "", "", err
	}
	n, err := s.number(ctx, p, id)
	if err != nil {
		return nil, "", "", err
	}
	return s.WA.Download(ctx, n.ID, msgID)
}

func (s *Service) ListChats(ctx context.Context, p *Principal, id string, limit, offset int, unread bool) ([]*db.Chat, error) {
	if err := p.need(ScopeRead); err != nil {
		return nil, err
	}
	n, err := s.number(ctx, p, id)
	if err != nil {
		return nil, err
	}
	return s.DB.ListChats(ctx, n.ID, limit, offset, unread)
}

func (s *Service) MarkRead(ctx context.Context, p *Principal, id, chat string) (int, error) {
	if err := p.need(ScopeSend); err != nil {
		return 0, err
	}
	n, err := s.number(ctx, p, id)
	if err != nil {
		return 0, err
	}
	return s.WA.MarkRead(ctx, n.ID, chat)
}

func (s *Service) Typing(ctx context.Context, p *Principal, id, chat string, on, audio bool) error {
	if err := p.need(ScopeSend); err != nil {
		return err
	}
	n, err := s.number(ctx, p, id)
	if err != nil {
		return err
	}
	return s.WA.Typing(ctx, n.ID, chat, on, audio)
}

func (s *Service) Contacts(ctx context.Context, p *Principal, id string) ([]*wa.Contact, error) {
	if err := p.need(ScopeRead); err != nil {
		return nil, err
	}
	n, err := s.number(ctx, p, id)
	if err != nil {
		return nil, err
	}
	return s.WA.Contacts(ctx, n.ID)
}

func (s *Service) Check(ctx context.Context, p *Principal, id string, phones []string) ([]*wa.CheckResult, error) {
	if err := p.need(ScopeRead); err != nil {
		return nil, err
	}
	n, err := s.number(ctx, p, id)
	if err != nil {
		return nil, err
	}
	return s.WA.Check(ctx, n.ID, phones)
}

// ---------- Webhooks ----------

type WebhookInput struct {
	URL         *string  `json:"url,omitempty"`
	Events      []string `json:"events,omitempty"`
	NumberID    *string  `json:"number_id,omitempty"`
	AllAccounts bool     `json:"all_accounts,omitempty"`
	Active      *bool    `json:"active,omitempty"`
	Description *string  `json:"description,omitempty"`
}

func validEvent(e string) bool {
	if e == "*" || e == "message.*" || e == "number.*" {
		return true
	}
	return slices.Contains(EventTypes, e)
}

func validURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return BadRequest("'url' must be an absolute http(s) URL")
	}
	return nil
}

func (s *Service) webhook(ctx context.Context, p *Principal, id string) (*db.Webhook, error) {
	w, err := s.DB.GetWebhook(ctx, id)
	if err != nil || w.AccountID != p.Account.ID {
		return nil, NotFound("webhook")
	}
	if p.Restricted() && (w.NumberID == nil || !slices.Contains(p.Key.NumberIDs, *w.NumberID)) {
		return nil, NotFound("webhook")
	}
	return w, nil
}

func (s *Service) ListWebhooks(ctx context.Context, p *Principal) ([]*db.Webhook, error) {
	if err := p.need(ScopeManage); err != nil {
		return nil, err
	}
	list, err := s.DB.ListWebhooks(ctx, p.Account.ID)
	if err != nil {
		return nil, err
	}
	out := []*db.Webhook{}
	for _, w := range list {
		if p.Restricted() && (w.NumberID == nil || !slices.Contains(p.Key.NumberIDs, *w.NumberID)) {
			continue
		}
		w.Secret = ""
		out = append(out, w)
	}
	return out, nil
}

func (s *Service) CreateWebhook(ctx context.Context, p *Principal, in *WebhookInput) (*db.Webhook, error) {
	if err := p.need(ScopeManage); err != nil {
		return nil, err
	}
	if in.URL == nil {
		return nil, BadRequest("'url' is required")
	}
	if err := validURL(*in.URL); err != nil {
		return nil, err
	}
	if len(in.Events) == 0 {
		in.Events = []string{"*"}
	}
	for _, e := range in.Events {
		if !validEvent(e) {
			return nil, BadRequest("unknown event %q; valid: *, message.*, number.*, %s", e, strings.Join(EventTypes, ", "))
		}
	}
	if in.AllAccounts && (!p.IsAdmin() || p.Restricted()) {
		return nil, Forbidden("only administrators can create all_accounts webhooks")
	}
	w := &db.Webhook{ID: secure.NewID("whk"), AccountID: p.Account.ID, AllAccounts: in.AllAccounts, URL: *in.URL,
		Secret: secure.NewWebhookSecret(), Events: in.Events, Active: true}
	if in.Description != nil {
		w.Description = *in.Description
	}
	if in.NumberID != nil && *in.NumberID != "" {
		n, err := s.number(ctx, p, *in.NumberID)
		if err != nil {
			return nil, err
		}
		w.NumberID = &n.ID
	} else if p.Restricted() {
		return nil, Forbidden("this API key is limited to specific numbers: set number_id")
	}
	if p.Account.Origin == "open" {
		if hooks, err := s.DB.ListWebhooks(ctx, p.Account.ID); err != nil {
			return nil, err
		} else if len(hooks) >= maxOpenWebhooks {
			return nil, Forbidden("this account already has %d webhooks (maximum)", maxOpenWebhooks)
		}
	}
	if err := s.DB.CreateWebhook(ctx, w); err != nil {
		return nil, err
	}
	return w, nil
}

func (s *Service) GetWebhook(ctx context.Context, p *Principal, id string) (*db.Webhook, error) {
	if err := p.need(ScopeManage); err != nil {
		return nil, err
	}
	w, err := s.webhook(ctx, p, id)
	if err != nil {
		return nil, err
	}
	w.Secret = ""
	return w, nil
}

func (s *Service) UpdateWebhook(ctx context.Context, p *Principal, id string, in *WebhookInput, rotate bool) (*db.Webhook, error) {
	if err := p.need(ScopeManage); err != nil {
		return nil, err
	}
	w, err := s.webhook(ctx, p, id)
	if err != nil {
		return nil, err
	}
	if in.URL != nil {
		if err := validURL(*in.URL); err != nil {
			return nil, err
		}
		w.URL = *in.URL
	}
	if in.Events != nil {
		for _, e := range in.Events {
			if !validEvent(e) {
				return nil, BadRequest("unknown event %q", e)
			}
		}
		w.Events = in.Events
	}
	if in.Active != nil {
		w.Active = *in.Active
	}
	if in.Description != nil {
		w.Description = *in.Description
	}
	if in.NumberID != nil {
		if *in.NumberID == "" {
			if p.Restricted() {
				return nil, Forbidden("this API key is limited to specific numbers")
			}
			w.NumberID = nil
		} else {
			n, err := s.number(ctx, p, *in.NumberID)
			if err != nil {
				return nil, err
			}
			w.NumberID = &n.ID
		}
	}
	if rotate {
		w.Secret = secure.NewWebhookSecret()
	}
	if err := s.DB.UpdateWebhook(ctx, w); err != nil {
		return nil, err
	}
	if !rotate {
		w.Secret = ""
	}
	return w, nil
}

func (s *Service) DeleteWebhook(ctx context.Context, p *Principal, id string) error {
	if err := p.need(ScopeManage); err != nil {
		return err
	}
	w, err := s.webhook(ctx, p, id)
	if err != nil {
		return err
	}
	return s.DB.DeleteWebhook(ctx, w.ID)
}

func (s *Service) TestWebhook(ctx context.Context, p *Principal, id string) (*events.Envelope, error) {
	if err := p.need(ScopeManage); err != nil {
		return nil, err
	}
	w, err := s.webhook(ctx, p, id)
	if err != nil {
		return nil, err
	}
	return s.Bus.PublishTo(ctx, w.ID, p.Account.ID, "webhook.test", map[string]any{
		"message": "Test event from wa-interface. Verify the X-WAI-Signature header with your webhook secret.", "webhook_id": w.ID})
}

func (s *Service) Deliveries(ctx context.Context, p *Principal, id string, limit int) ([]*db.Delivery, error) {
	if err := p.need(ScopeManage); err != nil {
		return nil, err
	}
	w, err := s.webhook(ctx, p, id)
	if err != nil {
		return nil, err
	}
	return s.DB.ListDeliveries(ctx, w.ID, limit)
}

func (s *Service) RetryDelivery(ctx context.Context, p *Principal, webhookID, deliveryID string) error {
	if err := p.need(ScopeManage); err != nil {
		return err
	}
	w, err := s.webhook(ctx, p, webhookID)
	if err != nil {
		return err
	}
	if err := s.DB.RetryDelivery(ctx, w.ID, deliveryID); err != nil {
		return NotFound("delivery")
	}
	select {
	case s.Bus.Wake <- struct{}{}:
	default:
	}
	return nil
}

// ---------- Events (polling) ----------

type EventsQuery struct {
	After    int64
	Types    []string
	NumberID string
	Limit    int
	Wait     time.Duration
	All      bool
}

type EventsResult struct {
	Events    []*db.Event `json:"events"`
	NextAfter int64       `json:"next_after"`
}

func (s *Service) Events(ctx context.Context, p *Principal, q EventsQuery) (*EventsResult, error) {
	if err := p.need(ScopeRead); err != nil {
		return nil, err
	}
	f := db.EventFilter{AccountID: p.Account.ID, After: q.After, Types: q.Types, Limit: q.Limit}
	if q.All {
		if !p.IsAdmin() || p.Restricted() {
			return nil, Forbidden("only administrators can read all accounts' events")
		}
		f.AllAccounts = true
	}
	if q.NumberID != "" {
		n, err := s.number(ctx, p, q.NumberID)
		if err != nil {
			return nil, err
		}
		f.NumberIDs = []string{n.ID}
	} else if p.Restricted() {
		f.NumberIDs = p.Key.NumberIDs
	}
	if q.Wait > 30*time.Second {
		q.Wait = 30 * time.Second
	}
	var sub chan struct{}
	if q.Wait > 0 {
		var cancel func()
		sub, cancel = s.Bus.Subscribe()
		defer cancel()
	}
	deadline := time.After(q.Wait)
	for {
		list, err := s.DB.ListEvents(ctx, f)
		if err != nil {
			return nil, err
		}
		if len(list) > 0 || q.Wait == 0 {
			next := q.After
			if len(list) > 0 {
				next = list[len(list)-1].Seq
			}
			return &EventsResult{Events: list, NextAfter: next}, nil
		}
		select {
		case <-sub:
		case <-deadline:
			return &EventsResult{Events: list, NextAfter: q.After}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// ---------- Admin ----------

func (s *Service) requireAdmin(p *Principal) error {
	if !p.IsAdmin() || p.Restricted() || !p.Has(ScopeManage) {
		return Forbidden("administrator API key required")
	}
	return nil
}

type AccountSummary struct {
	*db.Account
	Numbers int `json:"numbers"`
}

func (s *Service) AdminAccounts(ctx context.Context, p *Principal) ([]*AccountSummary, error) {
	if err := s.requireAdmin(p); err != nil {
		return nil, err
	}
	accs, err := s.DB.ListAccounts(ctx)
	if err != nil {
		return nil, err
	}
	nums, err := s.DB.ListAllNumbers(ctx)
	if err != nil {
		return nil, err
	}
	count := map[string]int{}
	for _, n := range nums {
		count[n.AccountID]++
	}
	out := []*AccountSummary{}
	for _, a := range accs {
		out = append(out, &AccountSummary{Account: a, Numbers: count[a.ID]})
	}
	return out, nil
}

func (s *Service) AdminDeleteAccount(ctx context.Context, p *Principal, id string) error {
	if err := s.requireAdmin(p); err != nil {
		return err
	}
	if id == p.Account.ID {
		return BadRequest("you cannot delete your own account")
	}
	nums, err := s.DB.ListNumbers(ctx, id)
	if err != nil {
		return err
	}
	for _, n := range nums {
		_ = s.WA.Logout(ctx, n.ID)
	}
	return s.DB.DeleteAccount(ctx, id)
}

type InviteInput struct {
	Note           string `json:"note,omitempty"`
	MaxUses        int    `json:"max_uses,omitempty"`
	ExpiresInHours int    `json:"expires_in_hours,omitempty"`
}

type InviteWithCode struct {
	*db.Invite
	Code string `json:"code"`
}

func (s *Service) AdminCreateInvite(ctx context.Context, p *Principal, in *InviteInput) (*InviteWithCode, error) {
	if err := s.requireAdmin(p); err != nil {
		return nil, err
	}
	if in.MaxUses <= 0 {
		in.MaxUses = 1
	}
	inv := &db.Invite{ID: secure.NewID("inv"), Note: in.Note, MaxUses: in.MaxUses}
	if in.ExpiresInHours > 0 {
		t := time.Now().Add(time.Duration(in.ExpiresInHours) * time.Hour).UTC()
		inv.ExpiresAt = &t
	}
	code := "inv_" + secure.RandomString(24)
	if err := s.DB.CreateInvite(ctx, inv, secure.Hash(code), p.Account.ID); err != nil {
		return nil, err
	}
	return &InviteWithCode{Invite: inv, Code: code}, nil
}

func (s *Service) AdminInvites(ctx context.Context, p *Principal) ([]*db.Invite, error) {
	if err := s.requireAdmin(p); err != nil {
		return nil, err
	}
	return s.DB.ListInvites(ctx)
}

func (s *Service) AdminDeleteInvite(ctx context.Context, p *Principal, id string) error {
	if err := s.requireAdmin(p); err != nil {
		return err
	}
	return s.DB.DeleteInvite(ctx, id)
}

// ---------- Public pairing page ----------

type PairPageState struct {
	Label     string    `json:"label"`
	ExpiresAt time.Time `json:"expires_at"`
	*QRResult
}

func (s *Service) pairNumber(ctx context.Context, token string) (*db.Number, error) {
	n, err := s.DB.GetNumberByPairToken(ctx, secure.Hash(token))
	if err != nil {
		return nil, NotFound("pairing link (expired or already used)")
	}
	return n, nil
}

func (s *Service) PairPage(ctx context.Context, token string, start bool) (*PairPageState, error) {
	n, err := s.pairNumber(ctx, token)
	if err != nil {
		return nil, err
	}
	if _, pairing := s.WA.PairingState(n.ID); start && !pairing && n.Status != wa.StatusConnected {
		if err := s.WA.StartPairing(ctx, n); err != nil && !errors.Is(err, wa.ErrAlreadyConnected) {
			return nil, err
		}
		n, _ = s.DB.GetNumber(ctx, n.ID)
	}
	return &PairPageState{Label: n.Label, ExpiresAt: *n.PairTokenExpiresAt, QRResult: s.qrResult(n)}, nil
}

// PairPageQR returns the current QR code as a PNG, starting pairing again if it had stopped.
func (s *Service) PairPageQR(ctx context.Context, token string) ([]byte, error) {
	if _, err := s.PairPage(ctx, token, true); err != nil {
		return nil, err
	}
	n, err := s.pairNumber(ctx, token)
	if err != nil {
		return nil, err
	}
	for range 50 { // WhatsApp needs a moment to issue the first code
		if qr, _ := s.WA.PairingState(n.ID); qr != "" {
			return qrcode.Encode(qr, qrcode.Medium, 400)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return nil, newErr(409, "not_pairing", "no QR code to show: the number is already connected or WhatsApp did not answer")
}

func (s *Service) PairPageCode(ctx context.Context, token, phone string) (string, error) {
	n, err := s.pairNumber(ctx, token)
	if err != nil {
		return "", err
	}
	return s.pairCode(ctx, n, phone)
}

// SetOnlineForTest replaces the check that the sign-in number is connected.
func (s *Service) SetOnlineForTest(f func(string) bool) { s.online = f }
