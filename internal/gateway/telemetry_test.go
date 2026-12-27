package gateway

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linlay/error-hub-server/internal/modules/profile"
	"github.com/linlay/error-hub-server/internal/platform"
)

func contract(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "contracts", "v1", name+".json"))
	if err != nil || !json.Valid(data) {
		t.Fatal(name, err)
	}
	return string(data)
}

func count(t *testing.T, db *sql.DB, query string) int64 {
	t.Helper()
	var n int64
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestProfileDeviceName(t *testing.T) {
	f, _ := newSSOEnv(t)
	post := func(name string, status int) {
		t.Helper()
		body := strings.Replace(contract(t, "profile"), "{", fmt.Sprintf(`{"deviceName":%q,`, name), 1)
		checkDesktopResponse(t, f.request("POST", "/api/v1/profile", body, "", func(r *http.Request) {
			r.Header.Set("X-Device-ID", strings.Repeat("a", 32))
		}), status)
	}
	for _, invalid := range []string{"  ", "PC\n01", "/Users/private", "C:\\Users", strings.Repeat("机", 97)} {
		post(invalid, 400)
	}
	post("Studio", 204)
	f.now = f.now.Add(time.Minute)
	post("设计组 · 02", 204)
	admin := checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices", "", "admin"), 200)
	var page profile.DevicePage
	if err := json.Unmarshal([]byte(admin), &page); err != nil || len(page.Items) != 1 || page.Items[0].DeviceName != "设计组 · 02" {
		t.Fatalf("renamed installation: %s, %v", admin, err)
	}
	reader := checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices", "", "reader"), 200)
	if !strings.Contains(reader, page.Items[0].InstallationID) || strings.Contains(reader, "deviceName") || strings.Contains(reader, "设计组") {
		t.Fatal("reader should see only the installation ID without the name")
	}
}

func TestProfileBudget(t *testing.T) {
	f := newErrorFixture(t)
	db := f.hub.db
	original := contract(t, "profile")
	post := func(raw string, status int) {
		t.Helper()
		checkDesktopResponse(t, f.request("POST", "/api/v1/profile", raw, "", func(r *http.Request) { r.Header.Set("X-Device-ID", f.sample.DeviceID) }), status)
	}
	for _, v := range []string{`"none"`, `"node 22.0"`, `"1.0 /home/user"`, `""`, `null`, `12`} {
		post(strings.Replace(original, `"5.9"`, v, 1), 400)
	}
	for _, v := range []string{`"brand":"n",`, `"path":"/etc",`, `"os":"linux",`, `"userId":"n",`, `"token":null,`} {
		post(strings.Replace(original, "{", "{"+v, 1), 400)
	}
	post(strings.Replace(original, `"zsh"`, `"zsh":"2", "z\u0073h"`, 1), 400)
	for _, field := range []string{`"serial":1`, `"memoryGB":0`, `"model":"x:y"`, `"model":"/Users/name"`, `"cpuCores":2.1`, `"diskFreeBucket":"23GB"`} {
		post(strings.Replace(original, `"hardware": {`, `"hardware": {`+field+",", 1), 400)
	}
	post(strings.Replace(original, `"zsh"`, `"ssh"`, 1), 400)
	post(strings.Replace(original, "desktop_bundled", "standalone_linux", 1), 400)
	post(strings.Replace(original, "desktop_bundled", "browser", 1), 400)
	post(strings.Replace(original, `"desktop":`, `"brand":`, 1), 400)
	if n := count(t, db, "SELECT count(*) FROM client_profile"); n != 0 {
		t.Fatal(n)
	}
	post(original, 204)
	before := count(t, db, "SELECT total_changes()")
	initial := f.now
	f.now = f.now.Add(time.Minute)
	post(original, 204)
	if count(t, db, "SELECT total_changes()") != before {
		t.Fatal("duplicate profile caused a write")
	}
	post(strings.ReplaceAll(original, "0.6.0", "0.6.1"), 204)
	post(strings.ReplaceAll(original, "0.6.0", "0.6.2"), 204)
	if n := count(t, db, "SELECT count(*) FROM client_profile_daily WHERE version='0.6.1' AND devices=1"); n != 1 {
		t.Fatal("wrong version after same day refresh")
	}
	if count(t, db, "SELECT sum(devices) FROM client_profile_daily") != 1 {
		t.Fatal("double counted device")
	}
	f.now = initial.Add(24 * time.Hour)
	post(original, 204)
	if count(t, db, "SELECT count(*) FROM client_profile") != 1 || count(t, db, "SELECT sum(devices) FROM client_profile_daily") != 2 {
		t.Fatal("daily rollover")
	}
	before = count(t, db, "SELECT total_changes()")
	for _, path := range []string{"profiles/summary", "profiles/versions", "profiles/toolchains", "overview"} {
		body := checkDesktopResponse(t, f.request("GET", "/admin/"+path, "", "admin"), 200)
		if path == "profiles/summary" && (!strings.Contains(body, "Apple") || !strings.Contains(body, "other")) {
			t.Fatal(body)
		}
		if !strings.Contains(body, "devices") || strings.Contains(body, "hash") {
			t.Fatal(body)
		}
	}
	if count(t, db, "SELECT total_changes()") != before {
		t.Fatal("admin reads caused writes")
	}
	checkDesktopResponse(t, f.request("GET", "/admin/profiles/summary?days=4", "", "admin"), 400)
	checkDesktopResponse(t, f.request("GET", "/admin/profiles/summary?brand=x", "", "admin"), 400)
	if err := f.hub.Clean(t.Context(), f.now.AddDate(0, 0, 91)); err != nil {
		t.Fatal(err)
	}
	if count(t, db, "SELECT count(*) FROM client_profile") != 0 || count(t, db, "SELECT count(*) FROM client_profile_daily") != 2 {
		t.Fatal("retention")
	}
	if err := f.hub.Clean(t.Context(), f.now.AddDate(0, 0, 181)); err != nil {
		t.Fatal(err)
	}
	if count(t, db, "SELECT count(*) FROM client_profile_daily") != 0 {
		t.Fatal("daily retention")
	}
}

func TestFeedbackScopeAndAudit(t *testing.T) {
	f := newErrorFixture(t)
	f.now = time.Now().UTC()
	db := f.hub.db
	const submit = "/api/v1/feedback"
	const list = "/admin/feedback"
	const id = "00000000000000000000000000000010"
	const path = list + "/" + id
	post := func(body string, status int) {
		t.Helper()
		checkDesktopResponse(t, f.request("POST", submit, body, ""), status)
	}
	raw := contract(t, "feedback")
	post(strings.Replace(raw, "hardware", "toolchains", 1), 400)
	post(strings.Replace(raw, "cpuCores", "brand", 1), 400)
	post(strings.Replace(raw, `"context": {`, `"context": {"path":"unsafe",`, 1), 400)
	post(strings.Replace(raw, "Windows", strings.Repeat("长", 1400), 1), 400)
	post(strings.Replace(raw, "{", `{"requireAuth":true,`, 1), 401)
	post(raw, 201)
	post(raw, 201)
	post(strings.Replace(raw, "Windows", "New", 1), 409)
	post(`{"feedbackId":"00000000000000000000000000000020","category":"feature","content":"private-text","contact":"private-contact"}`, 201)
	if count(t, db, "SELECT count(*) FROM feedback") != 2 || count(t, db, "SELECT count(*) FROM feedback WHERE context IS NULL") != 1 {
		t.Fatal("optional context or retry failed")
	}
	get := func(url string, status int) string {
		t.Helper()
		return checkDesktopResponse(t, f.request("GET", url, "", "admin"), status)
	}
	if res := get(list+"?category=bug&os=win32&version=0.6.0", 200); !strings.Contains(res, `"total":1`) || strings.Contains(res, "private-") {
		t.Fatal(res)
	}
	if res := get(path, 200); !strings.Contains(res, "cpuCores") || !strings.Contains(res, "eventIds") {
		t.Fatal(res)
	}
	if _, err := db.Exec("INSERT INTO accounts VALUES('reader',x'00',?)", f.project); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO sessions VALUES(?,?,?)", hash("reader"), "reader", time.Now().Unix()+600); err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{list, path, path + "/history", "/admin/audit"} {
		checkDesktopResponse(t, f.request("GET", url, "", "reader"), 403)
	}
	checkDesktopResponse(t, f.request("GET", "/admin/profiles/summary", "", "reader"), 200)
	checkDesktopResponse(t, f.request("GET", "/admin/usage/summary", "", "reader"), 200)
	checkDesktopResponse(t, f.request("GET", "/admin/usage/summary", "", "reader", func(r *http.Request) { r.Header.Set("X-Project-ID", "other") }), 403)
	checkDesktopResponse(t, f.request("GET", "/admin/profiles/summary", "", "reader", func(r *http.Request) { r.Header.Set("X-Project-ID", "other") }), 403)
	checkDesktopResponse(t, f.request("PUT", path, `{"status":"closed"}`, "reader"), 403)
	if err := f.hub.addProject(Project{Name: "other", ID: random(16), Kind: "client", Environment: "test", Enabled: true}, "admin"); err != nil {
		t.Fatal(err)
	}
	for k := range f.hub.projects {
		if k != f.project {
			checkDesktopResponse(t, f.request("GET", path, "", "admin", func(r *http.Request) { r.Header.Set("X-Project-ID", k) }), 404)
		}
	}
	update := func(status string, code int) {
		t.Helper()
		checkDesktopResponse(t, f.request("PUT", path, fmt.Sprintf(`{"status":%q}`, status), "admin"), code)
	}
	update("unknown", 400)
	update("planned", 200)
	update("planned", 200)
	if _, err := db.Exec("CREATE TRIGGER fail_audit BEFORE INSERT ON audit_log BEGIN SELECT raise(ABORT,'test'); END"); err != nil {
		t.Fatal(err)
	}
	update("closed", 503)
	if n := count(t, db, "SELECT count(*) FROM feedback WHERE status='planned'"); n != 1 {
		t.Fatal("audit failure was not atomic")
	}
	if res := get(path+"/history", 200); !strings.Contains(res, "planned") || strings.Contains(res, "closed") || strings.Count(res, "planned") != 1 {
		t.Fatal(res)
	}
	if res := get("/admin/audit", 200); strings.Contains(res, "private-") || strings.Contains(res, "Windows") || !strings.Contains(res, "feedback.status") {
		t.Fatal(res)
	}
	if err := f.hub.Clean(t.Context(), f.now.AddDate(0, 0, 181)); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"feedback", "feedback_history", "audit_log"} {
		if count(t, db, "SELECT count(*) FROM "+table) != 0 {
			t.Fatal("retention", table)
		}
	}
}

func TestTelemetryConcurrentRetry(t *testing.T) {
	f := newErrorFixture(t)
	raw := contract(t, "profile")
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			rec := f.request("POST", "/api/v1/profile", raw, "", func(r *http.Request) { r.Header.Set("X-Device-ID", f.sample.DeviceID) })
			if rec.Code != 204 {
				t.Errorf("unexpected response: %d", rec.Code)
			}
		})
	}
	wg.Wait()
	if count(t, f.hub.db, "SELECT sum(devices) FROM client_profile_daily") != 1 {
		t.Fatal("duplicate")
	}
}

func TestCatalogUpgrade(t *testing.T) {
	cfg := Config{Dir: t.TempDir(), InitialPassword: random(16)}
	db, err := sql.Open("sqlite", filepath.Join(cfg.Dir, "catalog.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`CREATE TABLE projects(id TEXT PRIMARY KEY,name TEXT NOT NULL,environment TEXT NOT NULL,kind TEXT NOT NULL,enabled INTEGER NOT NULL,token_hash BLOB,UNIQUE(name,environment));
 INSERT INTO projects VALUES('desktop','desktop','','client',1,NULL)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	now := time.Now()
	for i := range 2 {
		h, err := Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if count(t, h.db, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('usage_daily','usage_device_dedup','rollout_flag','rollout_channel','rollout_snapshot')") != 5 {
			t.Fatal("missing additive telemetry tables")
		}
		if count(t, h.db, "SELECT count(*) FROM pragma_journal_mode WHERE journal_mode='wal'") != 1 || count(t, h.db, "PRAGMA foreign_keys") != 1 {
			t.Fatal("catalog pragmas")
		}
		if _, err = h.reader.Exec("DELETE FROM sessions"); err == nil {
			t.Fatal("dashboard connection is writable")
		}
		f := errorFixture{handler: h.Handler(), project: "desktop"}
		f.sample.DeviceID = random(16)
		raw := strings.Replace(contract(t, "client"), "1797060720000", fmt.Sprint(now.UnixMilli()), 1)
		before := count(t, h.db, "SELECT total_changes()")
		checkDesktopResponse(t, f.request("POST", collectPath, raw, ""), 204)
		if before != count(t, h.db, "SELECT total_changes()") {
			t.Fatal("error event wrote to catalog")
		}
		stats, err := h.projects["desktop"].gateway.desktopErrors.DailyStats(t.Context(), now)
		if err != nil || len(stats) != 1 || stats[0].Total != 1 {
			t.Fatal("upgrade or retry", i, stats, err)
		}
		if i == 0 {
			if _, err = h.db.Exec("INSERT INTO audit_log VALUES(1,1,'system','a','project','test',''),(?,1,'system','b','project','test','')", platform.AuditLimit); err != nil {
				t.Fatal(err)
			}
			tx, err := h.db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			if err = platform.Audit(tx, "admin", "member.created", "member", "reader", "desktop"); err != nil {
				t.Fatal(err)
			}
			if err = tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if count(t, h.db, "SELECT min(seq) FROM audit_log") != platform.AuditLimit {
				t.Fatal("audit cap")
			}
		} else if count(t, h.db, "SELECT count(*) FROM audit_log") != 1 {
			t.Fatal("retention on startup")
		}
		h.Close()
	}
	dir := t.TempDir()
	db, err = sql.Open("sqlite", filepath.Join(dir, "catalog.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("CREATE TABLE projects(id TEXT PRIMARY KEY,enabled INTEGER)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if h, err := Open(Config{Dir: dir}); err == nil || !strings.Contains(err.Error(), "incompatible projects schema") {
		if h != nil {
			h.Close()
		}
		t.Fatal(err)
	}
}

func TestProfileCapacityAndVersionTotals(t *testing.T) {
	f := newErrorFixture(t)
	raw := contract(t, "profile")
	day := f.now.UTC().Format(time.DateOnly)
	if _, err := f.hub.db.Exec(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<?)
 INSERT INTO client_profile_daily SELECT ?,?,'desktop_bundled','1.0.'||x,'darwin',1 FROM n`, profile.MaxDailyGroups, f.project, day); err != nil {
		t.Fatal(err)
	}
	post := func(body string, code int) {
		t.Helper()
		checkDesktopResponse(t, f.request("POST", "/api/v1/profile", body, "", func(r *http.Request) { r.Header.Set("X-Device-ID", f.sample.DeviceID) }), code)
	}
	post(raw, 429)
	if count(t, f.hub.db, "SELECT count(*) FROM client_profile") != 0 {
		t.Fatal("quota failure partially committed")
	}
	post(strings.ReplaceAll(raw, "0.6.0", "1.0.1"), 204)
	versions := checkDesktopResponse(t, f.request("GET", "/admin/profiles/versions", "", "admin"), 200)
	var rows []profile.Bin
	if json.Unmarshal([]byte(versions), &rows) != nil || len(rows) != 13 {
		t.Fatal(versions)
	}
	var total int
	for _, row := range rows {
		total += row.Devices
	}
	if total != profile.MaxDailyGroups+1 {
		t.Fatal("truncated daily totals", total)
	}
}

func TestTelemetryHeadersAndPause(t *testing.T) {
	f := newErrorFixture(t)
	bodies := map[string]string{
		"profile":  contract(t, "profile"),
		"feedback": contract(t, "feedback"),
		"usage":    strings.Replace(contract(t, "usage"), "2026-12-22", f.now.AddDate(0, 0, -1).Format(time.DateOnly), 1),
		"rollout":  contract(t, "rollout"),
	}
	for _, header := range []string{"Referer", "Cookie", "X-User-Id", "X-Brand", "X-Api-Key", "X-Instance-ID", "X-Project-Name"} {
		for path, body := range bodies {
			checkDesktopResponse(t, f.request("POST", "/api/v1/"+path, body, "", func(r *http.Request) {
				if path != "feedback" {
					r.Header.Set("X-Device-ID", f.sample.DeviceID)
				}
				r.Header.Set(header, "invalid")
			}), 400)
		}
	}
	checkDesktopResponse(t, f.request("POST", "/api/v1/feedback", bodies["feedback"], "", func(r *http.Request) { r.Header.Set("X-Device-ID", f.sample.DeviceID) }), 400)
	checkDesktopResponse(t, f.request("PUT", "/admin/projects/"+f.project, `{"enabled":false}`, "admin"), 200)
	for _, path := range []string{"profile", "feedback", "usage", "rollout"} {
		checkDesktopResponse(t, f.request("POST", "/api/v1/"+path, "{}", ""), 404)
	}
}

func TestLinuxProfile(t *testing.T) {
	f := newErrorFixture(t)
	svc := parseConnection(t, checkDesktopResponse(t, f.request("POST", "/admin/projects", `{"name":"backend","environment":"production","kind":"service"}`, "admin"), 201))
	const body = `{"deploymentMode":"standalone_linux","channel":"stable","version":"0.6.0","os":"linux","osVersion":"ubuntu-24.04","arch":"amd64","toolchains":{"apt":"2.7.14","go":"1.26.0"}}`
	send := func(token string, code int) {
		t.Helper()
		checkDesktopResponse(t, f.request("POST", "/api/v1/profile", body, "", func(r *http.Request) {
			r.Header.Set("X-Project-ID", svc.Project.ID)
			r.Header.Set("X-Instance-ID", f.sample.DeviceID)
			r.Header.Set("Authorization", "Bearer "+token)
		}), code)
	}
	send("invalid", 401)
	send(svc.Token, 204)
	if n := count(t, f.hub.db, "SELECT count(*) FROM client_profile WHERE deployment_mode='standalone_linux'"); n != 1 {
		t.Fatal(n)
	}
}

func TestTelemetryExamples(t *testing.T) {
	for _, n := range []string{"profile", "feedback", "rollout", "usage"} {
		contract(t, n)
	}
}
