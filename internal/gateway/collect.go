package gateway

import (
	"crypto/rsa"
	"crypto/subtle"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/golang-jwt/jwt/v5"
	"github.com/linlay/error-hub-server/internal/modules/errors/desktoperrors"
)

type reportClaims struct {
	jwt.RegisteredClaims
	Project string `json:"project_id"`
	Scope   string `json:"scope"`
	Name    string `json:"name"`
}

func validClaim(s string) bool {
	return len(s) > 0 && len(s) <= 256 && strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0
}

// Both credentials use pinned RSA keys. Never discover keys from a token header.
func verifyJWT(raw string, claims jwt.Claims, key *rsa.PublicKey, issuer, audience string, now time.Time) *jwt.Token {
	if key == nil || issuer == "" || audience == "" || len(raw) > 16384 {
		return nil
	}
	token, err := jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) { return key, nil },
		jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(issuer), jwt.WithAudience(audience),
		jwt.WithExpirationRequired(), jwt.WithIssuedAt(), jwt.WithTimeFunc(func() time.Time { return now }), jwt.WithStrictDecoding())
	if err != nil || !token.Valid || token.Header["crit"] != nil {
		return nil
	}
	sub, _ := claims.GetSubject()
	iat, _ := claims.GetIssuedAt()
	exp, _ := claims.GetExpirationTime()
	if !validClaim(sub) || iat == nil || exp == nil || !exp.After(iat.Time) {
		return nil
	}
	return token
}

func (h *Hub) reporter(raw, project, scope string, now time.Time) (*desktoperrors.Account, int) {
	var c reportClaims
	token := verifyJWT(raw, &c, h.cfg.SSOPublicKey, h.cfg.SSOIssuer, h.cfg.SSOAudience, now)
	if token == nil || token.Header["typ"] != "at+jwt" {
		return nil, 401
	}
	if fixedClient(project) {
		if c.Project != "" || !slices.Contains(strings.Fields(c.Scope), "telemetry") {
			return nil, 403
		}
	} else if len(c.Audience) != 1 || c.ExpiresAt.Sub(c.IssuedAt.Time) > 15*time.Minute {
		return nil, 401
	} else if c.Project != project || c.Scope != scope {
		return nil, 403
	}
	if !validClaim(c.Name) {
		c.Name = ""
	}
	return &desktoperrors.Account{Issuer: c.Issuer, Subject: c.Subject, Name: c.Name}, 0
}

// Upgraded clients can still have an opaque database key. Only the four
// fixed client projects are addressable by name, never a service or another environment.
func (h *Hub) collector(id string) (Project, bool) {
	if !fixedClient(id) {
		p, ok := h.lookup(id)
		return p, ok && !(p.Kind == "client" && p.Environment == "" && fixedClient(p.Name))
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, p := range h.projects {
		if p.Kind == "client" && p.Environment == "" && p.Name == id {
			return p, true
		}
	}
	return Project{}, false
}

func (h *Hub) allowsCollectorHost(host string) bool {
	if len(h.cfg.AllowedHosts) > 0 {
		for _, allowed := range h.cfg.AllowedHosts {
			if strings.EqualFold(host, allowed) {
				return true
			}
		}
		return false
	}
	if name, port, err := net.SplitHostPort(host); err == nil {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 || net.JoinHostPort(name, port) != host {
			return false
		}
		if name == "::1" {
			return true
		}
		host = name
	}
	return host == "127.0.0.1" || host == "[::1]" || strings.EqualFold(host, "localhost")
}

func (h *Hub) collect(w http.ResponseWriter, r *http.Request) {
	project := r.Header.Get("X-Project-ID")
	p, ok := h.collector(project)
	if len(r.Header.Values("X-Project-ID")) != 1 || !ok || !p.Enabled {
		writeError(w, 404, "Collector not available")
		return
	}
	g := p.gateway
	if !g.desktopErrorsAvailable(w) || !g.allowReport(w, r) {
		return
	}
	now := g.reportNow()
	account, ok := h.authorizeReport(w, r, p, "errors:write", now)
	if !ok {
		return
	}
	idHeader, forbidden := "X-Device-ID", "X-Instance-ID"
	if p.Kind == "service" {
		idHeader, forbidden = forbidden, idHeader
	}
	if !validReportHeaders(r, forbidden) {
		desktopErrorsFailure(w, desktoperrors.ErrInvalid)
		return
	}
	if len(r.Header.Values(idHeader)) != 1 {
		desktopErrorsFailure(w, desktoperrors.ErrInvalid)
		return
	}
	body, ok := desktopBody(w, r, desktoperrors.MaxBytes)
	if !ok {
		return
	}
	var err error
	if fixedClient(project) {
		err = g.desktopErrors.RecordClient(r.Context(), body, project, r.Header.Get(idHeader), account, now)
	} else {
		err = g.desktopErrors.Record(r.Context(), body, r.Header.Get(idHeader), account, now)
	}
	if err == desktoperrors.ErrAuthRequired {
		invalidCredential(w)
		return
	}
	if err != nil {
		desktopErrorsFailure(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Hub) authorizeReport(w http.ResponseWriter, r *http.Request, p Project, scope string, now time.Time) (*desktoperrors.Account, bool) {
	auth := r.Header.Values("Authorization")
	var account *desktoperrors.Account
	if len(auth) > 0 || p.Kind == "service" {
		if len(auth) != 1 {
			invalidCredential(w)
			return nil, false
		}
		scheme, raw, found := strings.Cut(auth[0], " ")
		if !found || !strings.EqualFold(scheme, "Bearer") || raw == "" || strings.ContainsAny(raw, ", \r\n\t") {
			invalidCredential(w)
			return nil, false
		}
		if p.Kind == "service" {
			if p.TokenPending || subtle.ConstantTimeCompare(hash(raw), p.digest) != 1 {
				invalidCredential(w)
				return nil, false
			}
		} else {
			var status int
			account, status = h.reporter(raw, r.Header.Get("X-Project-ID"), scope, now)
			if status == 401 {
				invalidCredential(w)
				return nil, false
			}
			if status != 0 {
				writeError(w, status, "Report not authorized")
				return nil, false
			}
		}
	}

	return account, true
}
func validReportHeaders(r *http.Request, forbidden string) bool {
	for _, name := range []string{forbidden, "Proxy-Authorization", "Cookie", "X-Api-Key", "X-Admin-Token", "X-Goog-Api-Key", "Referer", "X-User-Id", "X-Username", "X-Email"} {
		if len(r.Header.Values(name)) != 0 {
			return false
		}
	}
	return true
}
func invalidCredential(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeError(w, 401, "Invalid report credential")
}
