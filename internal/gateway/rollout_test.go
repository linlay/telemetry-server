package gateway

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/linlay/error-hub-server/internal/modules/rollout"
	"github.com/linlay/error-hub-server/internal/platform"
)

func signingKey(t *testing.T) (string, ed25519.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	data, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "sign.pem")
	if err = os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: data}), 0600); err != nil {
		t.Fatal(err)
	}
	return path, pub
}

func TestRolloutLifecycle(t *testing.T) {
	f := newErrorFixture(t)
	db := f.hub.db
	path, pub := signingKey(t)
	const adminPath = "/admin/rollout/"
	const endpoint = "/api/v1/rollout"
	context := contract(t, "rollout")
	device := func(r *http.Request) { r.Header.Set("X-Device-ID", f.sample.DeviceID) }
	pull := func(code int) string {
		t.Helper()
		return checkDesktopResponse(t, f.request("POST", endpoint, context, "", device), code)
	}
	status := func() rollout.Status {
		t.Helper()
		var v rollout.Status
		raw := checkDesktopResponse(t, f.request("GET", adminPath+"status", "", "admin"), 200)
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	send := func(method, view string, body map[string]any, code int) string {
		t.Helper()
		if _, ok := body["revision"]; !ok {
			body["revision"] = status().Revision
		}
		b, _ := json.Marshal(body)
		return checkDesktopResponse(t, f.request(method, adminPath+view, string(b), "admin"), code)
	}
	flag := func(enabled bool) map[string]any {
		return map[string]any{"key": "new-panel", "value": map[string]any{"key": "new-panel", "enabled": enabled, "rules": []any{map[string]any{"percent": 100, "channel": "beta", "minVersion": "0.5.9", "maxVersion": "0.6.0", "deploymentMode": "desktop_bundled", "os": "darwin"}}}}
	}
	send("PUT", "flags", flag(true), 204)
	send("POST", "publish", map[string]any{}, 503)
	pull(503)
	getKey := func() string { return checkDesktopResponse(t, f.request("GET", adminPath+"key", "", "admin"), 200) }
	if !strings.Contains(getKey(), `"jwk":null`) {
		t.Fatal("disabled key")
	}
	var err error
	if f.hub.rollout, err = rollout.New(path, "", f.hub.reader); err != nil {
		t.Fatal(err)
	}
	var exported struct {
		PublicKey []byte
		JWK       platform.JWK
	}
	if json.Unmarshal([]byte(getKey()), &exported) != nil || !pub.Equal(ed25519.PublicKey(exported.PublicKey)) || exported.JWK != expectedJWK(pub) {
		t.Fatal(exported)
	}
	pull(404)
	for _, bad := range []string{`"subject":"me"`, `"channel":"stable"`, `"brand":"x"`, `"nonce":"bad"`} {
		checkDesktopResponse(t, f.request("POST", endpoint, strings.Replace(context, "{", "{"+bad+",", 1), "", device), 400)
	}
	checkDesktopResponse(t, f.request("POST", endpoint, context, "admin", device), 400)
	checkDesktopResponse(t, f.request("POST", endpoint, context, ""), 400)
	for _, r := range []string{`{}`, `{"percent":-1}`, `{"percent":100,"percent":0}`, `{"percent":101}`, `{"percent":1,"minVersion":"0.10.0","maxVersion":"0.9.9"}`, `{"percent":1,"script":"echo"}`} {
		send("PUT", "flags", map[string]any{"key": "test", "value": json.RawMessage(`{"key":"test","enabled":true,"rules":[` + r + `]}`)}, 400)
	}
	artifact := map[string]any{"os": "darwin", "arch": "arm64", "url": "http://invalid.test", "sha256": strings.Repeat("a", 64)}
	channel := func() map[string]any {
		return map[string]any{"key": "beta", "value": map[string]any{"channel": "beta", "version": "0.6.1-beta.1", "artifacts": []any{artifact}, "rules": []any{map[string]int{"percent": 100}}}}
	}
	send("PUT", "channels", channel(), 400)
	artifact["url"] = "https://example.test/update.dmg"
	stale := status().Revision
	send("PUT", "channels", channel(), 204)
	send("POST", "publish", map[string]any{"revision": stale}, 409)
	var simulation map[string]any
	if err = json.Unmarshal([]byte(context), &simulation); err != nil {
		t.Fatal(err)
	}
	simulation["deviceId"] = f.sample.DeviceID
	if body := send("POST", "simulate", simulation, 200); !strings.Contains(body, `"new-panel":true`) || !strings.Contains(body, "update.dmg") {
		t.Fatal(body)
	}
	pull(404)
	send("POST", "publish", map[string]any{}, 200)
	check := func(version int, enabled bool) {
		t.Helper()
		var res rollout.Signed
		raw := pull(200)
		if json.Unmarshal([]byte(raw), &res) != nil || !ed25519.Verify(pub, res.Payload, res.Signature) {
			t.Fatal("signature", raw)
		}
		var d rollout.Decision
		sum := sha256.Sum256([]byte(f.sample.DeviceID + "\x00" + context))
		if json.Unmarshal(res.Payload, &d) != nil || d.Kid != res.Kid || d.Kid != expectedJWK(pub).Kid || d.RequestHash != hex.EncodeToString(sum[:]) || d.Project != f.project || d.Version != version || d.Flags["new-panel"] != enabled || d.Release == nil || d.Release.URL != artifact["url"] || d.Expires <= d.At {
			t.Fatal(d)
		}
	}
	check(1, true)

	send("PUT", "flags", flag(false), 204)
	check(1, true)
	if _, err = db.Exec("CREATE TRIGGER reject_publish BEFORE INSERT ON audit_log BEGIN SELECT raise(ABORT,'test'); END"); err != nil {
		t.Fatal(err)
	}
	send("POST", "publish", map[string]any{}, 503)
	check(1, true)
	if _, err = db.Exec("DROP TRIGGER reject_publish"); err != nil {
		t.Fatal(err)
	}
	send("POST", "publish", map[string]any{}, 200)
	check(2, false)
	send("POST", "rollback", map[string]any{}, 200)
	check(3, true)
	s := status()
	if s.Flags[0].Enabled || s.History[0].Restored != 1 || len(s.History) != 3 || count(t, db, "SELECT count(*) FROM audit_log WHERE action LIKE 'rollout.%'") != 6 {
		t.Fatal(s)
	}
	cfg := f.hub.cfg
	cfg.SigningKey = path
	restarted, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	f.handler = restarted.Handler()
	check(3, true)
	before := count(t, restarted.db, "SELECT total_changes()")
	var wg sync.WaitGroup
	for i := range 300 {
		wg.Go(func() {
			rec := f.request("POST", endpoint, context, "", device, func(r *http.Request) { r.RemoteAddr = fmt.Sprintf("192.0.2.%d:8080", i%30+1) })
			var v rollout.Signed
			if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &v) != nil || !ed25519.Verify(pub, v.Payload, v.Signature) || v.Version != 3 {
				t.Error("concurrent decision", rec.Code)
			}
		})
	}
	wg.Wait()
	if count(t, restarted.db, "SELECT total_changes()") != before {
		t.Fatal("pull modified catalog")
	}
	send("DELETE", "flags", map[string]any{"key": "new-panel"}, 204)
	if len(status().Flags) != 0 {
		t.Fatal("draft not deleted")
	}
	check(3, true)
	pathB, pubB := signingKey(t)
	archive := filepath.Join(t.TempDir(), "keys.json")
	write := func(keys ...any) {
		data, _ := json.Marshal(map[string]any{"keys": keys})
		if err := os.WriteFile(archive, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	a, b := expectedJWK(pub), expectedJWK(pubB)
	padded, wrongType := b, b
	padded.X += "="
	wrongType.Kty = "EC"
	for _, bad := range []any{a, padded, wrongType, map[string]string{"kty": "OKP", "crv": "Ed25519", "x": b.X, "kid": b.Kid, "d": "private"}} {
		write(a, bad)
		if _, err := rollout.New(path, archive, f.hub.reader); err == nil {
			t.Fatal("bad archive accepted")
		}
	}
	write(b)
	if _, err := rollout.New(pathB, archive, f.hub.reader); err != rollout.ErrSnapshot {
		t.Fatal("missing historical key", err)
	}
	write(a, b)
	cfg.SigningArchive = archive
	restart := func(key string) {
		cfg.SigningKey = key
		h, err := Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { h.Close() })
		f.handler = h.Handler()
	}
	pubA := pub
	pub = pubB
	restart(pathB)
	check(3, true)
	send("POST", "publish", map[string]any{}, 200)
	check(4, false)
	send("POST", "rollback", map[string]any{}, 200)
	check(5, true)
	pub = pubA
	restart(path)
	check(5, true)
	send("POST", "rollback", map[string]any{}, 200)
	check(6, false)
	if _, err = db.Exec("UPDATE rollout_snapshot SET signature=zeroblob(64) WHERE version=6"); err != nil {
		t.Fatal(err)
	}
	if _, err = rollout.New(path, archive, f.hub.reader); err != rollout.ErrSnapshot {
		t.Fatal("invalid signature accepted", err)
	}
}

func expectedJWK(pub ed25519.PublicKey) platform.JWK {
	return platform.JWK{Kty: "OKP", Crv: "Ed25519", Kid: fmt.Sprintf("%x", sha256.Sum256(pub)), X: base64.RawURLEncoding.EncodeToString(pub)}
}

func TestRolloutQuality(t *testing.T) {
	f := newErrorFixture(t)
	r := f.sample
	r.Severity = "fatal"
	r.Version = "0.6.0"
	f.send(t, r)
	checkDesktopResponse(t, f.request("POST", "/api/v1/feedback", contract(t, "feedback"), ""), 201)
	body := checkDesktopResponse(t, f.request("GET", "/admin/rollout/quality?version=0.6.0", "", "admin"), 200)
	if strings.TrimSpace(body) != `{"events":1,"fatal":1,"feedback":1}` {
		t.Fatal(body)
	}
	if _, err := f.hub.db.Exec("INSERT INTO accounts VALUES('reader',X'00',?);", f.project); err != nil {
		t.Fatal(err)
	}
	if _, err := f.hub.db.Exec("INSERT INTO sessions VALUES(?,?,?)", hash("reader"), "reader", int64(4102444800)); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"key", "status", "quality?version=0.6.0", "flags", "channels"} {
		checkDesktopResponse(t, f.request("GET", "/admin/rollout/"+path, "", "reader"), 403)
	}
	checkDesktopResponse(t, f.request("POST", "/admin/rollout/publish", "{}", "reader"), 403)
}

func TestErrorDeploymentAndPreviewVersions(t *testing.T) {
	f := newErrorFixture(t)
	legacy := strings.Replace(sampleReport, f.sample.EventID, random(16), 1)
	checkDesktopResponse(t, f.request("POST", collectPath, legacy, ""), 204)
	body := strings.Replace(strings.Replace(sampleReport, "0.5.83", "0.6.1-beta.1", 1), "{", `{"deploymentMode":"desktop_bundled",`, 1)
	checkDesktopResponse(t, f.request("POST", collectPath, strings.Replace(body, "desktop_bundled", "standalone_linux", 1), ""), 400)
	checkDesktopResponse(t, f.request("POST", collectPath, body, ""), 204)
	if f.page(t, "").Summary.Events != 2 || f.page(t, "?deploymentMode=desktop_bundled&version=0.6.1-beta.1").Summary.Events != 1 || f.page(t, "?deploymentMode=browser").Summary.Events != 0 {
		t.Fatal("unexpected deployment counts")
	}
	checkDesktopResponse(t, f.request("GET", issuesPath+"?deploymentMode=invalid", "", "admin"), 400)
}

func TestLinuxUsageAndRollout(t *testing.T) {
	f := newErrorFixture(t)
	svc := parseConnection(t, checkDesktopResponse(t, f.request("POST", "/admin/projects", `{"name":"test-service","environment":"production","kind":"service"}`, "admin"), 201))
	service := func(r *http.Request) {
		r.Header.Set("X-Project-ID", svc.Project.ID)
		r.Header.Set("X-Instance-ID", f.sample.DeviceID)
		r.Header.Set("Authorization", "Bearer "+svc.Token)
	}
	f.hub.projects[svc.Project.ID].gateway.reportNow = func() time.Time { return f.now }
	for _, name := range []string{"usage", "rollout"} {
		endpoint := "/api/v1/" + name
		raw := strings.Replace(contract(t, name), "2026-12-22", f.now.AddDate(0, 0, -1).Format(time.DateOnly), 1)
		checkDesktopResponse(t, f.request("POST", endpoint, raw, "", service), 400)
		raw = strings.NewReplacer("desktop_bundled", "standalone_linux", "darwin", "linux").Replace(raw)
		checkDesktopResponse(t, f.request("POST", endpoint, raw, "", service, func(r *http.Request) { r.Header.Del("Authorization") }), 401)
		code := 204
		if name == "rollout" {
			code = 503
		}
		checkDesktopResponse(t, f.request("POST", endpoint, raw, "", service), code)
	}
}

func TestRolloutVerifiedSubject(t *testing.T) {
	f := newErrorFixture(t)
	path, _ := signingKey(t)
	m, err := rollout.New(path, "", f.hub.reader)
	if err != nil {
		t.Fatal(err)
	}
	f.hub.rollout = m
	ctx := t.Context()
	revision := func() string {
		s, err := m.Status(ctx, f.hub.reader, f.project)
		if err != nil {
			t.Fatal(err)
		}
		return s.Revision
	}
	if err = m.Edit(ctx, f.hub.db, f.project, "admin", "flags", "panel", revision(), json.RawMessage(`{"key":"panel","enabled":true,"rules":[{"percent":100,"subjects":["tester"]}]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Publish(ctx, f.hub.db, f.project, "admin", revision(), false); err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f.hub.cfg.SSOPublicKey = &key.PublicKey
	f.hub.cfg.SSOIssuer = "https://identity.invalid"
	f.hub.cfg.SSOAudience = "telemetry"
	for _, tc := range []struct {
		subject, scope string
		code           int
		match          bool
	}{
		{"", "", 200, false}, {"tester", "feedback:write", 403, false}, {"other", "rollout:read", 200, false}, {"tester", "rollout:read", 200, true},
	} {
		jwtToken := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": f.hub.cfg.SSOIssuer, "aud": "telemetry", "sub": tc.subject, "iat": f.now.Unix(), "exp": f.now.Unix() + 600, "scope": tc.scope, "project_id": f.project})
		jwtToken.Header["typ"] = "at+jwt"
		signed, err := jwtToken.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		body := checkDesktopResponse(t, f.request("POST", "/api/v1/rollout", contract(t, "rollout"), "", func(r *http.Request) {
			r.Header.Set("X-Device-ID", f.sample.DeviceID)
			if tc.subject != "" {
				r.Header.Set("Authorization", "Bearer "+signed)
			}
		}), tc.code)
		if strings.Contains(body, "tester") || strings.Contains(body, `"panel":true`) != tc.match {
			t.Fatal(tc)
		}
	}
}

func TestRolloutHistoryLimitAndExampleDrafts(t *testing.T) {
	f := newErrorFixture(t)
	ctx := t.Context()
	key, _ := signingKey(t)
	m, err := rollout.New(key, "", f.hub.reader)
	if err != nil {
		t.Fatal(err)
	}
	status := func() rollout.Status {
		s, err := m.Status(ctx, f.hub.reader, f.project)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	for kind, name := range map[string]string{"flag": "new-work-panel", "channel": "beta"} {
		if err = m.Edit(ctx, f.hub.db, f.project, "admin", kind+"s", name, status().Revision, []byte(contract(t, kind))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = m.Publish(ctx, f.hub.db, f.project, "admin", status().Revision, true); err == nil {
		t.Fatal("rollback without history")
	}
	for range 52 {
		if _, err = m.Publish(ctx, f.hub.db, f.project, "admin", status().Revision, false); err != nil {
			t.Fatal(err)
		}
	}
	s := status()
	if len(s.History) != 50 || s.History[49].Version != 3 || s.Current.Version != 52 {
		t.Fatal("snapshot retention", s.History)
	}
	if m.Active(f.project) != 1 || m.Active("other") != 0 {
		t.Fatal("cross-project flag counts")
	}
}
