package app

import (
	"context"
	"errors"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"wa-interface/internal/db"
	"wa-interface/internal/secure"
)

const (
	claimTTL        = 7 * 24 * time.Hour
	maxOpenWebhooks = 20
)

// allow applies a token bucket named by key.
func (s *Service) allow(key string, every time.Duration, burst int) bool {
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	if len(s.limits) > 20000 { // bound memory: forget everyone rather than grow forever
		clear(s.limits)
	}
	l, ok := s.limits[key]
	if !ok {
		l = rate.NewLimiter(rate.Every(every), burst)
		s.limits[key] = l
	}
	return l.Allow()
}

func rateLimited(what string) *Error {
	return newErr(429, "rate_limited", "too many %s, retry later", what)
}

type SignupInput struct {
	Name       string `json:"name"`
	Email      string `json:"email,omitempty"`
	Kind       string `json:"kind,omitempty"`        // human | agent
	InviteCode string `json:"invite_code,omitempty"` // only needed when open signup is off

	// Optional one-call onboarding: add a WhatsApp number and a webhook right away.
	ConnectNumber bool     `json:"connect_number,omitempty"`
	NumberLabel   string   `json:"number_label,omitempty"`
	Phone         string   `json:"phone,omitempty"` // also returns a code to type on that phone
	WebhookURL    string   `json:"webhook_url,omitempty"`
	WebhookEvents []string `json:"webhook_events,omitempty"`
}

type SignupResult struct {
	Account  *db.Account    `json:"account"`
	APIKey   *KeyWithSecret `json:"api_key"`
	Claim    *Claim         `json:"claim,omitempty"` // absent when no sign-in method is configured
	Number   *NumberView    `json:"number,omitempty"`
	Pairing  *Pairing       `json:"pairing,omitempty"`
	Webhook  *db.Webhook    `json:"webhook,omitempty"`
	Warnings []string       `json:"warnings,omitempty"`
	Next     []string       `json:"next_steps"`
}

// Claim is the link a human opens to become the owner of an account created for them.
type Claim struct {
	URL       string    `json:"claim_url"`
	ExpiresAt time.Time `json:"expires_at"`
	Hint      string    `json:"hint"`
}

func (s *Service) Signup(ctx context.Context, ip string, in *SignupInput) (*SignupResult, error) {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 100 {
		return nil, BadRequest("'name' is required (max 100 characters)")
	}
	if in.Kind == "" {
		in.Kind = "human"
	}
	if in.Kind != "human" && in.Kind != "agent" {
		return nil, BadRequest("'kind' must be 'human' or 'agent'")
	}
	// Check everything that can be wrong before creating the account.
	if in.WebhookURL != "" {
		if err := validURL(in.WebhookURL); err != nil {
			return nil, err
		}
		for _, e := range in.WebhookEvents {
			if !validEvent(e) {
				return nil, BadRequest("unknown event %q in webhook_events", e)
			}
		}
	}
	code := strings.TrimSpace(in.InviteCode)
	if code == "" && !s.Cfg.OpenSignup {
		return nil, Forbidden("'invite_code' is required: ask an administrator for one")
	}
	if !s.allow("signup:"+ip, 10*time.Minute, 10) || (code == "" && !s.allow("signup:*", 10*time.Second, 100)) {
		return nil, rateLimited("signups")
	}
	acc := &db.Account{ID: secure.NewID("acc"), Name: in.Name, Kind: in.Kind, Origin: "open"}
	if code != "" {
		if !(s.Cfg.SignupCode != "" && secure.Equal(code, s.Cfg.SignupCode)) {
			if err := s.DB.ConsumeInvite(ctx, secure.Hash(code)); err != nil {
				if errors.Is(err, db.ErrNotFound) {
					return nil, Forbidden("invalid, expired or used-up invite code")
				}
				return nil, err
			}
		}
		acc.Origin = "invite"
	}
	if e := strings.TrimSpace(in.Email); e != "" {
		acc.Email = &e
	}
	if err := s.DB.CreateAccount(ctx, acc); err != nil {
		return nil, err
	}
	key, err := s.createKey(ctx, acc.ID, "default", AllScopes, nil)
	if err != nil {
		return nil, err
	}
	res := &SignupResult{Account: acc, APIKey: key}
	// From here on the account exists: report problems as warnings so the key is never lost.
	if !s.canSignIn(ctx) {
		// A claim link would lead nowhere.
	} else if res.Claim, err = s.newClaim(ctx, acc.ID); err != nil {
		res.Warnings = append(res.Warnings, "claim link: "+AsError(err).Message)
	}
	p := &Principal{Account: acc, Key: key.APIKey}
	if in.WebhookURL != "" {
		if res.Webhook, err = s.CreateWebhook(ctx, p, &WebhookInput{URL: &in.WebhookURL, Events: in.WebhookEvents}); err != nil {
			res.Warnings = append(res.Warnings, "webhook: "+AsError(err).Message)
		}
	}
	if in.ConnectNumber || in.Phone != "" || in.NumberLabel != "" {
		label := in.NumberLabel
		if label == "" {
			label = in.Name
		}
		if n, err := s.CreateNumber(ctx, p, &NumberInput{Label: &label, Phone: in.Phone}); err != nil {
			res.Warnings = append(res.Warnings, "number: "+AsError(err).Message+" (retry with POST /v1/numbers)")
		} else {
			res.Number, res.Pairing = n.Number, n.Pairing
		}
	}
	res.Next = signupNext(res)
	return res, nil
}

func signupNext(r *SignupResult) []string {
	next := []string{"Store api_key.key now: it is shown only once. Send it as 'Authorization: Bearer <key>'."}
	if r.Claim != nil {
		next = append(next, "Give claim.claim_url to the human who owns this account: they sign in there (WhatsApp, email or Google) to manage it from the dashboard.")
	}
	if r.Pairing != nil {
		next = append(next, "Ask the phone's owner to open pairing.pair_url and scan the QR code (or show them pairing.qr_url, or have them type pairing.code). Then poll GET /v1/numbers/"+r.Number.ID+" until status is 'connected'.")
	} else {
		next = append(next, "POST /v1/numbers {\"label\":\"...\"} to add a WhatsApp number, then have its owner open the returned pairing.pair_url and scan the QR code.")
	}
	if r.Webhook != nil {
		next = append(next, "Store webhook.secret: it verifies the X-WAI-Signature header of the events you receive.")
	} else {
		next = append(next, "POST /v1/webhooks {\"url\":\"https://...\",\"events\":[\"message.*\"]} to receive messages, or poll GET /v1/events.")
	}
	return next
}

func (s *Service) newClaim(ctx context.Context, accountID string) (*Claim, error) {
	token := "clm_" + secure.RandomString(32)
	exp := time.Now().Add(claimTTL).UTC()
	if err := s.DB.SetClaimToken(ctx, accountID, secure.Hash(token), exp); err != nil {
		return nil, err
	}
	return &Claim{URL: s.Cfg.PublicURL + "/claim/" + token, ExpiresAt: exp,
		Hint: "Single use. Whoever opens it first and signs in becomes the owner: send it only to the account's human."}, nil
}

// canSignIn reports whether a sign-in method is configured, even if momentarily offline.
func (s *Service) canSignIn(ctx context.Context) bool {
	m := s.AuthMethods(ctx)
	id, _ := s.DB.GetSetting(ctx, loginNumberKey)
	return m.Email || m.Google || id != ""
}

// NewClaim replaces the claim link of an account nobody owns yet.
func (s *Service) NewClaim(ctx context.Context, p *Principal) (*Claim, error) {
	if err := s.canLink(p); err != nil {
		return nil, err
	}
	if !s.canSignIn(ctx) {
		return nil, newErr(503, "method_unavailable", "no sign-in method is configured on this server yet")
	}
	if ids, err := s.DB.ListIdentities(ctx, p.Account.ID); err != nil {
		return nil, err
	} else if len(ids) > 0 {
		return nil, newErr(409, "already_claimed", "this account already has an owner; they can sign in at %s", s.Cfg.PublicURL)
	}
	return s.newClaim(ctx, p.Account.ID)
}

type ClaimInfo struct {
	AccountName string `json:"account_name"`
	Numbers     int    `json:"numbers"`
}

func (s *Service) ClaimInfo(ctx context.Context, token string) (*ClaimInfo, error) {
	a, err := s.DB.GetAccountByClaim(ctx, secure.Hash(token))
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, NotFound("claim link (expired or already used)")
		}
		return nil, err
	}
	nums, err := s.DB.ListNumbers(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	return &ClaimInfo{AccountName: a.Name, Numbers: len(nums)}, nil
}

// checkNumberQuota limits self-service accounts: each number keeps a WhatsApp connection open.
func (s *Service) checkNumberQuota(ctx context.Context, a *db.Account) error {
	if a.IsAdmin || a.Origin != "open" {
		return nil
	}
	nums, err := s.DB.ListNumbers(ctx, a.ID)
	if err != nil {
		return err
	}
	ids, err := s.DB.ListIdentities(ctx, a.ID)
	if err != nil {
		return err
	}
	if len(ids) == 0 && len(nums) >= s.Cfg.MaxNumbersUnverified {
		return newErr(403, "quota_exceeded", "an account without an owner is limited to %d number(s): have a human open its claim link (POST /v1/claim creates one) to raise the limit to %d", s.Cfg.MaxNumbersUnverified, s.Cfg.MaxNumbersVerified)
	}
	if len(nums) >= s.Cfg.MaxNumbersVerified {
		return newErr(403, "quota_exceeded", "this account already has %d numbers (maximum)", len(nums))
	}
	return nil
}
