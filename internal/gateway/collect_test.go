package gateway

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/linlay/error-hub-server/internal/modules/errors/desktoperrors"
	"github.com/linlay/error-hub-server/internal/modules/feedback"
)

func TestIdentityIsolation(t *testing.T) {
	f := newErrorFixture(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f.hub.cfg.SSOPublicKey = &key.PublicKey
	f.hub.cfg.SSOIssuer = "https://issuer.invalid"
	f.hub.cfg.SSOAudience = "errors"
	token := func(subject string, edits ...func(jwt.MapClaims)) string {
		claims := jwt.MapClaims{"iat": f.now.Unix(), "exp": f.now.Unix() + 300, "iss": f.hub.cfg.SSOIssuer, "aud": "errors", "scope": "errors:write", "project_id": f.project, "sub": subject, "name": "Sample user"}
		for _, edit := range edits {
			edit(claims)
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["typ"] = "at+jwt"
		s, err := tok.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return "Bearer " + s
	}
	post := func(code int, id int, values ...string) {
		body := strings.Replace(sampleReport, f.sample.EventID, fmt.Sprintf("%032x", id), 1)
		body = strings.Replace(body, "{", `{"requireAuth":true,`, 1)
		checkDesktopResponse(t, f.request("POST", collectPath, body, "", func(r *http.Request) {
			for _, v := range values {
				r.Header.Add("Authorization", v)
			}
		}), code)
	}
	good := token("user-a")
	feedbackReport := strings.Replace(contract(t, "feedback"), "{", `{"requireAuth":true,`, 1)
	for _, tc := range []struct {
		credential string
		code       int
	}{
		{good, 403},
		{token("user-a", func(c jwt.MapClaims) { c["scope"] = "feedback:write" }), 201},
	} {
		checkDesktopResponse(t, f.request("POST", "/api/v1/feedback", feedbackReport, "", func(r *http.Request) { r.Header.Set("Authorization", tc.credential) }), tc.code)
	}
	if count(t, f.hub.db, "SELECT count(*) FROM feedback WHERE account_subject='user-a'") != 1 {
		t.Fatal("feedback authorization")
	}

	post(401, 1)
	post(401, 1, "")
	post(401, 1, "Basic test")
	post(401, 1, good, good)
	post(401, 1, good+"bad")
	for field, value := range map[string]any{"iss": "wrong", "aud": "another", "iat": f.now.Unix() + 600, "exp": f.now.Unix() - 1, "sub": ""} {
		post(401, 1, token("user-a", func(c jwt.MapClaims) { c[field] = value }))
	}
	post(403, 1, token("user-a", func(c jwt.MapClaims) { c["project_id"] = "wrong" }))
	post(401, 1, token("user-a", func(c jwt.MapClaims) { c["aud"] = []string{"errors", "other"} }))
	post(401, 1, token("user-a", func(c jwt.MapClaims) { c["exp"] = f.now.Unix() + 901 }))
	post(403, 1, token("user-a", func(c jwt.MapClaims) { c["scope"] = "other" }))
	post(403, 1, token("user-a", func(c jwt.MapClaims) { c["scope"] = "other errors:write" }))
	for _, modify := range []func(*http.Request){
		func(r *http.Request) { r.Header.Del("X-Device-ID") },
		func(r *http.Request) { r.Header.Add("X-Device-ID", f.sample.DeviceID) },
		func(r *http.Request) { r.Header.Set("X-User-Id", "spoofed") },
	} {
		checkDesktopResponse(t, f.request("POST", collectPath, sampleReport, "", modify), 400)
	}
	checkDesktopResponse(t, f.request("POST", collectPath, sampleReport, "", func(r *http.Request) { r.Header.Set("Authorization", "Bearer invalid") }), 401)
	if f.page(t, "").Total != 0 {
		t.Fatal("invalid event stored")
	}
	f.send(t, f.sample)
	post(204, 1, good)
	post(204, 2, token("user-b"))
	for i := 3; i <= 24; i++ {
		post(204, i, good)
	}
	post(204, 2, good)
	page := f.page(t, "?host=desktop&authMode=authenticated")
	if page.Total != 1 || page.Summary.Accounts != 2 || page.Summary.Events != 23 || page.Items[0].Authenticated != 23 ||
		f.page(t, "?authMode=anonymous").Summary.Events != 1 {
		t.Fatal(page)
	}
	id := page.Items[0].ID
	path := issuesPath + "/" + id
	var impact desktoperrors.AccountPage
	for i := 1; i <= 2; i++ {
		raw := checkDesktopResponse(t, f.request("GET", fmt.Sprintf("%s/accounts?pageSize=1&page=%d&authMode=authenticated", path, i), "", "admin"), 200)
		if json.Unmarshal([]byte(raw), &impact) != nil || impact.Total != 2 || len(impact.Items) != 1 {
			t.Fatal(raw)
		}
		a := impact.Items[0]
		if a.Subject == "user-b" && a.Events != 1 || a.Subject == "user-a" && a.Events != 22 || f.page(t, "?accountRef="+a.Ref).Summary.Events != a.Events {
			t.Fatal(a)
		}
	}
	detail := f.detail(t, id)
	if len(detail.Events) != 20 || detail.Events[0].Account.Subject != "user-a" {
		t.Fatal("missing authenticated detail")
	}
	if _, err := f.hub.db.Exec("INSERT INTO accounts VALUES(?,?,?)", "reader", []byte("unused"), f.project); err != nil {
		t.Fatal(err)
	}
	if _, err := f.hub.db.Exec("INSERT INTO sessions VALUES(?,?,?)", hash("reader"), "reader", time.Now().Unix()+3600); err != nil {
		t.Fatal(err)
	}
	raw := checkDesktopResponse(t, f.request("GET", path, "", "reader"), 200)
	if strings.Contains(raw, "user-a") || strings.Contains(raw, `"account":`) || !strings.Contains(raw, `"authMode":"authenticated"`) {
		t.Fatal("wrong reader projection")
	}
	for _, url := range []string{path + "/accounts", path + "?accountRef=" + impact.Items[0].Ref, issuesPath + "?accountRef=" + impact.Items[0].Ref} {
		checkDesktopResponse(t, f.request("GET", url, "", "reader"), 403)
	}
	search := func(role string, status int) string {
		return checkDesktopResponse(t, f.request("POST", "/admin/report-accounts/search", `{"search":"User-b"}`, role), status)
	}
	search("reader", 403)
	if hits := search("admin", 200); !strings.Contains(hits, "user-b") || strings.Contains(hits, "user-a") {
		t.Fatal(hits)
	}
	f.now = f.now.Add(31 * 24 * time.Hour)
	if strings.TrimSpace(search("admin", 200)) != "[]" {
		t.Fatal("orphan account")
	}
	if f.page(t, "").Total != 0 {
		t.Fatal("expiry")
	}
	raw = checkDesktopResponse(t, f.request("GET", "/admin/stats/daily", "", "reader"), 200)
	if !strings.Contains(raw, `"authenticated":23`) || strings.Contains(raw, "user-") {
		t.Fatal(raw)
	}
}

func TestTelemetryCollectorHostPolicy(t *testing.T) {
	f := newErrorFixture(t)
	check := func(host string, code int) {
		t.Helper()
		for _, path := range []string{"events", "profile", "feedback", "usage", "rollout"} {
			checkDesktopResponse(t, f.request("POST", "/api/v1/"+path, "{}", "", func(r *http.Request) {
				r.Host = host
				r.Header.Set("X-Forwarded-Host", "localhost")
				r.Header.Set("X-Project-ID", "not-a-project")
			}), code)
		}
	}
	check("localhost:8188", 404)
	check("127.0.0.1", 404)
	check("[::1]:8188", 404)
	check("localhost.invalid", 403)
	f.hub.cfg.AllowedHosts = []string{"telemetry.example:8443"}
	check("localhost", 403)
	check("telemetry.example", 403)
	check("TELEMETRY.example:8443", 404)
}

func TestFixedClientSSO(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	h, err := Open(Config{Dir: t.TempDir(), InitialPassword: random(16), ProjectsFile: "../../projects.yml", SSOIssuer: "https://issuer.invalid", SSOAudience: "reports", SSOPublicKey: &key.PublicKey})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	now := time.Now()
	f := errorFixture{handler: h.Handler(), project: "desktop"}
	f.sample.DeviceID = strings.Repeat("1", 32)
	token := func(sub, name, typ, scope string) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"aud": []string{"business", "reports"}, "iss": h.cfg.SSOIssuer, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(), "scope": scope, "sub": sub, "name": name})
		tok.Header["typ"] = typ
		raw, err := tok.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return "Bearer " + raw
	}
	sample := strings.Replace(contract(t, "client"), "1797060720000", fmt.Sprint(now.UnixMilli()), 1)
	post := func(n int, credential string, status int) {
		body := strings.Replace(sample, strings.Repeat("0", 31)+"1", fmt.Sprintf("%032x", n), 1)
		checkDesktopResponse(t, f.request("POST", collectPath, body, "", func(r *http.Request) {
			if credential != "" {
				r.Header.Set("Authorization", credential)
			}
		}), status)
	}
	const scopes = "profile telemetry"
	post(1, token("A", "Alpha", "JWT", scopes), 401)
	post(1, token("A", "Alpha", "at+jwt", "profile"), 403)
	post(1, token("A", "Alpha", "at+jwt", scopes), 204)
	post(2, token("A", "New", "at+jwt", scopes), 204)
	post(3, token("B", "Beta", "at+jwt", scopes), 204)
	post(4, "", 204)
	p, _ := h.collector("desktop")
	s := p.gateway.desktopErrors
	page, err := s.List(t.Context(), nil, now)
	if err != nil || len(page.Items) != 1 || page.Items[0].Accounts != 2 || page.Items[0].Devices != 1 {
		t.Fatal(page, err)
	}
	for _, admin := range []bool{true, false} {
		detail, err := s.Detail(t.Context(), page.Items[0].ID, nil, now, admin)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range detail.Events {
			if !admin && e.Account != nil {
				t.Fatal("account disclosed")
			}
			if admin && strings.HasSuffix(e.EventID, "1") && (e.Account == nil || e.Account.Name != "Alpha") {
				t.Fatal("lost name snapshot")
			}
		}
	}
	for _, credential := range []string{"", token("A", "New", "at+jwt", scopes)} {
		body := contract(t, "feedback")
		if credential != "" {
			body = strings.Replace(body, "00000000000000000000000000000010", "00000000000000000000000000000012", 1)
		}
		checkDesktopResponse(t, f.request("POST", "/api/v1/feedback", body, "", func(r *http.Request) {
			r.Header.Set("X-Device-ID", f.sample.DeviceID)
			if credential != "" {
				r.Header.Set("Authorization", credential)
			}
		}), 201)
	}

	for query, want := range map[string]int{"A": 1, "new": 1, "missing": 0} {
		matches, err := feedback.List(t.Context(), h.reader, p.ID, url.Values{"account": {query}, "page": {"1"}}, h.now())
		if err != nil || matches.Total != want || len(matches.Items) != want {
			t.Fatal(query, matches, err)
		}
	}
}
