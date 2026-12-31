package gateway

import (
	"crypto/rsa"
	"net/http"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
)

func (f *errorFixture) bindingToken(t *testing.T, key *rsa.PrivateKey, extra jwt.MapClaims, typ string) string {
	t.Helper()
	c := jwt.MapClaims{"iss": "https://login.example.test", "aud": "desktop-login", "sub": "different", "iat": f.now.Unix(), "exp": f.now.Unix() + 600}
	for k, v := range extra {
		c[k] = v
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	delete(tok.Header, "typ")
	if typ != "" {
		tok.Header["typ"] = typ
	}
	raw, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (f *errorFixture) enableBinding(key *rsa.PrivateKey) {
	cfg := &f.hub.cfg
	cfg.BindingIssuer, cfg.BindingAudience = "https://login.example.test", "desktop-login"
	cfg.BindingPublicKey, cfg.EmployeeClaim = &key.PublicKey, "staffno"
}

func TestBindingCredential(t *testing.T) {
	f, key := newSSOEnv(t)
	const path = "/api/v1/org/binding"
	auth := func(value string) func(*http.Request) {
		return func(r *http.Request) {
			r.Header.Set("X-Device-ID", strings.Repeat("a", 32))
			r.Header.Set("Authorization", value)
		}
	}
	token := f.bindingToken(t, key, jwt.MapClaims{"staffno": "001"}, "")
	invalid := func(raw string) {
		t.Helper()
		rec := f.request("POST", path, "", "", auth("DesktopIdentity "+raw))
		checkDesktopResponse(t, rec, 401)
		if rec.Header().Get("WWW-Authenticate") != "DesktopIdentity" || strings.Contains(rec.Body.String(), raw) {
			t.Fatal("invalid challenge or exposed credential")
		}
	}
	invalid(token)
	f.enableBinding(key)
	invalid(token + "x")
	invalid(f.bindingToken(t, key, nil, "at+jwt"))
	for _, bad := range []jwt.MapClaims{
		{"iss": "wrong"}, {"aud": "other"}, {"aud": []string{"desktop-login", "other"}}, {"azp": "other"},
		{"scope": ""}, {"project_id": nil}, {"iat": nil}, {"iat": f.now.Unix() + 1}, {"exp": f.now.Unix() - 1},
		{"sub": ""}, {"nbf": f.now.Unix() + 5},
	} {
		invalid(f.bindingToken(t, key, bad, ""))
	}
	id := auth("DesktopIdentity " + token)
	for _, change := range []func(*http.Request){
		func(r *http.Request) { r.ContentLength = -1 },
		func(r *http.Request) { r.Header.Add("Authorization", "Bearer other") },
		func(r *http.Request) { r.Header.Set("Cookie", "a=b") },
	} {
		checkDesktopResponse(t, f.request("POST", path, "", "", id, change), 400)
	}
	checkDesktopResponse(t, f.request("POST", path+"?a=b", "", "", id), 400)
	checkDesktopResponse(t, f.request("POST", path, "", "", auth("Bearer "+token)), 401)
	checkDesktopResponse(t, f.request("DELETE", path, "", "", id), 401)
	checkDesktopResponse(t, f.request("POST", path, "", "", id, func(r *http.Request) { r.Header.Set("X-Project-ID", "mobile") }), 401)
	checkDesktopResponse(t, f.request("POST", "/api/v1/org/usage", "", "", id), 401)
	f.hub.cfg.EmployeeClaim = "employee"
	raw := f.bindingToken(t, key, jwt.MapClaims{"employee": "0002", "azp": "desktop-login"}, "")
	if got, ok := f.hub.cfg.bindingEmployee(raw, f.now); !ok || got != "0002" {
		t.Fatal("signed employee field was not preserved")
	}
}
