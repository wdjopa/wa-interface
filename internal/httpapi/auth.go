package httpapi

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"

	"wa-interface/internal/app"
)

// ---------- sign-in ----------

func (s *Server) authMethods(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.svc.AuthMethods(r.Context()))
}

// optionalPrincipal authenticates the request only if it carries a key.
func (s *Server) optionalPrincipal(r *http.Request) (*app.Principal, error) {
	key := apiKeyFrom(r)
	if key == "" {
		return nil, nil
	}
	return s.svc.Authenticate(r.Context(), key)
}

func (s *Server) startLogin(run func(ctx context.Context, w http.ResponseWriter, ip string, p *app.Principal, in *app.StartLoginInput) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in app.StartLoginInput
		if err := readJSON(r, &in, smallBody); err != nil {
			s.fail(w, r, err)
			return
		}
		p, err := s.optionalPrincipal(r)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		created(s, w, r)(run(r.Context(), w, clientIP(r), p, &in))
	}
}

func (s *Server) startWhatsApp(ctx context.Context, _ http.ResponseWriter, ip string, p *app.Principal, in *app.StartLoginInput) (any, error) {
	return s.svc.StartWhatsAppLogin(ctx, ip, p, in)
}

func (s *Server) startEmail(ctx context.Context, _ http.ResponseWriter, ip string, p *app.Principal, in *app.StartLoginInput) (any, error) {
	return s.svc.StartEmailLogin(ctx, ip, p, in)
}

const googleCookie = "wai_google"

func (s *Server) googleCookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: googleCookie, Value: value, Path: "/auth/google", MaxAge: maxAge, HttpOnly: true,
		Secure: strings.HasPrefix(s.svc.Cfg.PublicURL, "https://"), SameSite: http.SameSiteLaxMode}
}

func (s *Server) startGoogle(ctx context.Context, w http.ResponseWriter, ip string, p *app.Principal, in *app.StartLoginInput) (any, error) {
	h, u, err := s.svc.StartGoogleLogin(ctx, ip, p, in)
	if err != nil {
		return nil, err
	}
	http.SetCookie(w, s.googleCookie(h.LoginID+"."+h.Secret, 600))
	return map[string]string{"url": u}, nil
}

func (s *Server) googleCallback(w http.ResponseWriter, r *http.Request) {
	back := func(fragment url.Values) {
		http.SetCookie(w, s.googleCookie("", -1))
		http.Redirect(w, r, "/#"+fragment.Encode(), http.StatusSeeOther)
	}
	id, secret := "", ""
	if c, err := r.Cookie(googleCookie); err == nil {
		id, secret, _ = strings.Cut(c.Value, ".")
	}
	q := r.URL.Query()
	if id == "" || q.Get("state") != id || q.Get("code") == "" {
		back(url.Values{"login_error": {"La connexion Google a été annulée ou a expiré."}})
		return
	}
	if err := s.svc.FinishGoogleLogin(r.Context(), id, secret, q.Get("code")); err != nil {
		back(url.Values{"login_error": {app.AsError(err).Message}})
		return
	}
	back(url.Values{"login_id": {id}, "secret": {secret}})
}

func (s *Server) completeLogin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		LoginID string `json:"login_id"`
		Secret  string `json:"secret"`
	}
	if err := readJSON(r, &in, smallBody); err != nil {
		s.fail(w, r, err)
		return
	}
	reply(s, w, r)(s.svc.CompleteLogin(r.Context(), in.LoginID, in.Secret))
}

func (s *Server) verifyEmail(w http.ResponseWriter, r *http.Request) {
	var in struct {
		LoginID string `json:"login_id"`
		Secret  string `json:"secret"`
		Code    string `json:"code"`
	}
	if err := readJSON(r, &in, smallBody); err != nil {
		s.fail(w, r, err)
		return
	}
	reply(s, w, r)(s.svc.VerifyEmailLogin(r.Context(), in.LoginID, in.Secret, in.Code))
}

func (s *Server) signOut(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !p.Key.IsSession { // never revoke a tool's key from the dashboard's sign-out button
		w.WriteHeader(http.StatusNoContent)
		return
	}
	noContent(s, w, r, s.svc.RevokeKey(r.Context(), p, p.Key.ID))
}

func (s *Server) newClaim(w http.ResponseWriter, r *http.Request) {
	created(s, w, r)(s.svc.NewClaim(r.Context(), principal(r)))
}

func (s *Server) claimInfo(w http.ResponseWriter, r *http.Request) {
	reply(s, w, r)(s.svc.ClaimInfo(r.Context(), r.PathValue("token")))
}

func (s *Server) loginNumber(w http.ResponseWriter, r *http.Request) {
	id, err := s.svc.LoginNumberID(r.Context(), principal(r))
	reply(s, w, r)(map[string]string{"number_id": id}, err)
}

func (s *Server) setLoginNumber(w http.ResponseWriter, r *http.Request) {
	var in struct {
		NumberID string `json:"number_id"`
	}
	if err := readJSON(r, &in, smallBody); err != nil {
		s.fail(w, r, err)
		return
	}
	noContent(s, w, r, s.svc.SetLoginNumber(r.Context(), principal(r), in.NumberID))
}

func (s *Server) pairQR(w http.ResponseWriter, r *http.Request) {
	png, err := s.svc.PairPageQR(r.Context(), r.PathValue("token"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
}

// home serves the dashboard to browsers and the plain-text guide to agents that ask for text.
func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Vary", "Accept")
	w.Header().Set("Link", `</llms.txt>; rel="alternate"; type="text/plain", </openapi.yaml>; rel="service-desc"`)
	accept := r.Header.Get("Accept")
	if !strings.Contains(accept, "text/html") && (strings.Contains(accept, "text/markdown") || strings.Contains(accept, "text/plain")) {
		s.serveStatic("static/llms.txt", "text/plain; charset=utf-8")(w, r)
		return
	}
	s.serveStatic("static/index.html", "text/html; charset=utf-8")(w, r)
}

// ---------- client address ----------

// https://www.cloudflare.com/ips/
var cloudflareNets = parseNets("173.245.48.0/20 103.21.244.0/22 103.22.200.0/22 103.31.4.0/22 141.101.64.0/18 108.162.192.0/18 190.93.240.0/20 188.114.96.0/20 197.234.240.0/22 198.41.128.0/17 162.158.0.0/15 104.16.0.0/13 104.24.0.0/14 172.64.0.0/13 131.0.72.0/22 2400:cb00::/32 2606:4700::/32 2803:f800::/32 2405:b500::/32 2405:8100::/32 2a06:98c0::/29 2c0f:f248::/32")

func parseNets(list string) (out []*net.IPNet) {
	for _, c := range strings.Fields(list) {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic(err)
		}
		out = append(out, n)
	}
	return out
}

// clientIP returns the caller's address for rate limiting. Only the last X-Forwarded-For entry,
// written by our own proxy, is trusted; CF-Connecting-IP only when that proxy was called by Cloudflare.
func clientIP(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if f := strings.Split(r.Header.Get("X-Forwarded-For"), ","); f[len(f)-1] != "" {
		host = strings.TrimSpace(f[len(f)-1])
	}
	ip := net.ParseIP(host)
	for _, n := range cloudflareNets {
		if ip != nil && n.Contains(ip) {
			if c := net.ParseIP(r.Header.Get("CF-Connecting-IP")); c != nil {
				ip = c
			}
			break
		}
	}
	if ip == nil {
		return host
	}
	if ip.To4() == nil { // one IPv6 customer owns at least a /64
		return ip.Mask(net.CIDRMask(64, 128)).String()
	}
	return ip.String()
}

// logPath hides the secret part of pairing and claim links.
func logPath(p string) string {
	parts := strings.Split(p, "/")
	for i := 1; i < len(parts); i++ {
		if parts[i-1] == "pair" && strings.HasPrefix(parts[i], "pt_") || strings.HasPrefix(parts[i], "clm_") {
			parts[i] = "***"
		}
	}
	return strings.Join(parts, "/")
}
