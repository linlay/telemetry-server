package gateway

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/linlay/error-hub-server/internal/modules/notices"
	"github.com/linlay/error-hub-server/internal/modules/rollout"
	"github.com/linlay/error-hub-server/internal/platform"
	"github.com/linlay/error-hub-server/internal/store"
)

const noticeAdmin = "/admin/notices"
const noticePath = "/api/v1/notices"
const installationID = "abcdabcdabcdabcdabcdabcdabcdabcd"

func noticeDevice(r *http.Request) { r.Header.Set("X-Device-ID", installationID) }

func TestNoticeLifecycle(t *testing.T) {
	f, issuer := newSSOEnv(t)
	post := func(body string, status int) {
		t.Helper()
		checkDesktopResponse(t, f.request("POST", noticeAdmin, body, "admin"), status)
	}
	list := func() []notices.Notice {
		var page struct{ Items []notices.Notice }
		raw := checkDesktopResponse(t, f.request("GET", noticeAdmin, "", "admin"), 200)
		if err := json.Unmarshal([]byte(raw), &page); err != nil {
			t.Fatal(err)
		}
		return page.Items
	}
	post(fmt.Sprintf(`{"action":"save","draft":{"scope":"targeted","rule":{"percent":1,"os":"win32","subjects":["other"]},"title":"title","body":"private","startsAt":%d,"endsAt":%d}}`, f.now.Add(time.Hour).UnixMilli(), f.now.Add(2*time.Hour).UnixMilli()), 204)
	const test = `{"action":"test","id":1,"revision":1,"subject":"account-A"}`
	const publish = `{"action":"publish","id":1,"revision":1}`
	post(test, 503)
	path, pub := signingKey(t)
	var err error
	f.hub.rollout, err = rollout.New(path, "", f.hub.reader)
	if err != nil {
		t.Fatal(err)
	}
	f.hub.cfg.SSOPublicKey = nil
	post(test, 503)
	post(publish, 503)
	f.hub.cfg.SSOPublicKey = &issuer.PublicKey
	post(test, 204)
	post(publish, 204)
	post(publish, 409)
	if n := list(); len(n) != 2 || !n[0].Test || n[1].Test || n[0].Ends != f.now.Add(15*time.Minute).UnixMilli() || n[1].Rule.Percent != 1 || n[1].Revision != 2 {
		t.Fatal(n)
	}
	body := strings.Replace(contract(t, "rollout"), "{", `{"nonce":"`+installationID+`",`, 1)
	query := func(sub string, code int) string {
		t.Helper()
		return checkDesktopResponse(t, f.request("POST", noticePath, body, "", noticeDevice, func(r *http.Request) {
			if sub != "" {
				r.Header.Set("Authorization", "Bearer "+mintSSOToken(t, issuer, f.now, sub, ""))
			}
		}), code)
	}
	query("", 204)
	query("account-B", 204)
	var signed struct {
		SignedPayload, Signature []byte
		Kid                      string
	}
	var data struct {
		Purpose, ProjectID, RequestHash, Kid string
		Items                                []struct {
			ID            int
			Test, Account bool
			Receipt       string
		}
	}
	if json.Unmarshal([]byte(query("account-A", 200)), &signed) != nil || !ed25519.Verify(pub, signed.SignedPayload, signed.Signature) ||
		json.Unmarshal(signed.SignedPayload, &data) != nil || data.Kid != signed.Kid || data.Purpose != "notices" || data.ProjectID != "desktop" || data.RequestHash != platform.RequestHash(installationID, []byte(body)) || len(data.Items) != 1 || !data.Items[0].Test || !data.Items[0].Account || strings.Contains(string(signed.SignedPayload), "account-A") {
		t.Fatal("signed test delivery")
	}
	post(`{"action":"revoke","id":2,"revision":1}`, 204)
	query("account-A", 204)
	receipt := func(id int, event, device string, code int) {
		t.Helper()
		raw := fmt.Sprintf(`{"id":%d,"event":%q,"receipt":%q}`, id, event, data.Items[0].Receipt)
		checkDesktopResponse(t, f.request("POST", noticePath+"/receipt", raw, "", func(r *http.Request) { r.Header.Set("X-Device-ID", device) }), code)
	}
	f.now = f.now.Add(time.Hour)
	receipt(1, "shown", installationID, 400)
	receipt(2, "shown", strings.Repeat("b", 32), 400)
	receipt(2, "read", installationID, 400)
	for _, ev := range []string{"confirmed", "confirmed", "shown"} {
		receipt(2, ev, installationID, 204)
	}
	f.now = f.now.Add(23 * time.Hour)
	receipt(2, "shown", installationID, 400)
	if count(t, f.hub.db, "SELECT count(*) FROM notice_receipt") != 1 {
		t.Fatal("dedup")
	}
	if _, err = f.hub.db.Exec("UPDATE sessions SET expires=?", f.now.AddDate(1, 0, 0).Unix()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = store.CleanCatalog(t.Context(), f.hub.db, f.now.Add(30*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if n := list(); len(n) != 2 || n[0].Shown != 1 || n[0].Confirmed != 1 || n[1].Shown != 0 || count(t, f.hub.db, "SELECT count(*) FROM notice_receipt") != 0 {
			t.Fatal(n)
		}
	}
	// Two overlapping publications at the same instant, ordered by descending ID.
	start := f.now.Add(time.Minute)
	for _, id := range []int{3, 4} {
		post(fmt.Sprintf(`{"action":"save","draft":{"scope":"targeted","rule":{"percent":100,"os":"darwin","minVersion":"0.6.0","maxVersion":"0.6.1","subjects":["account-A"]},"title":"schedule","body":"private","startsAt":%d,"endsAt":%d}}`, start.UnixMilli(), start.Add(time.Minute).UnixMilli()), 204)
		post(fmt.Sprintf(`{"action":"publish","id":%d,"revision":1}`, id), 204)
	}
	query("account-A", 204)
	f.now = start
	query("", 204)
	query("account-B", 204)
	if json.Unmarshal([]byte(query("account-A", 200)), &signed) != nil || json.Unmarshal(signed.SignedPayload, &data) != nil ||
		len(data.Items) != 2 || data.Items[0].ID != 4 || data.Items[1].ID != 3 {
		t.Fatal("scheduled order")
	}
	original := body
	for _, mismatch := range []string{strings.Replace(original, "darwin", "win32", 1), strings.Replace(original, "0.6.0", "0.6.2", 1)} {
		body = mismatch
		query("account-A", 204)
	}
	body = original
	f.now = start.Add(time.Minute)
	query("account-A", 204)
	audit := checkDesktopResponse(t, f.request("GET", "/admin/audit", "", "admin"), 200)
	if strings.Contains(audit, "private") || strings.Contains(audit, "account-A") || !strings.Contains(audit, "notice.test") {
		t.Fatal("audit")
	}
}

func TestNoticeAccess(t *testing.T) {
	f, _ := newSSOEnv(t)
	checkDesktopResponse(t, f.request("GET", noticeAdmin, "", "reader"), 403)
	checkDesktopResponse(t, f.request("GET", noticeAdmin+"?before=0", "", "admin"), 400)
	checkDesktopResponse(t, f.request("GET", noticeAdmin, "", "admin", func(r *http.Request) { r.Header.Set("X-Project-ID", "mobile") }), 403)
	checkDesktopResponse(t, f.request("POST", noticeAdmin, strings.Repeat("x", 32769), "admin"), 413)
	for _, path := range []string{noticePath, noticePath + "/receipt"} {
		checkDesktopResponse(t, f.request("POST", path, strings.Repeat("x", 4097), "", noticeDevice), 413)
		checkDesktopResponse(t, f.request("POST", path, `{"staffno":"A"}`, "", noticeDevice), 400)
		checkDesktopResponse(t, f.request("POST", path, "{}", "", noticeDevice, func(r *http.Request) { r.Header.Set("Authorization", "Bearer invalid") }), 401)
	}
	for range 57 {
		checkDesktopResponse(t, f.request("POST", noticePath, "{}", "", noticeDevice), 400)
	}
	checkDesktopResponse(t, f.request("POST", noticePath, "{}", "", noticeDevice), 429)
	checkDesktopResponse(t, f.request("POST", noticePath+"/receipt", "{}", "", noticeDevice), 400)
}
