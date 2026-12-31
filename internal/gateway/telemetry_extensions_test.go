package gateway

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/linlay/error-hub-server/internal/modules/feedback"
	"github.com/linlay/error-hub-server/internal/modules/org"
	"github.com/linlay/error-hub-server/internal/modules/profile"
)

func newSSOEnv(t *testing.T) (*errorFixture, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	h, err := Open(Config{
		Dir:             t.TempDir(),
		InitialPassword: "test-password",
		Proxies:         []string{"10.0.0.0/8"},
		SSOIssuer:       "https://sso.example.test",
		SSOAudience:     "telemetry",
		SSOPublicKey:    &key.PublicKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	for _, p := range []Project{
		{ID: "desktop", Name: "desktop", Environment: "", Kind: "client", Enabled: true},
		{ID: "mobile", Name: "mobile", Environment: "", Kind: "client", Enabled: true},
	} {
		if err := h.addProject(p, "admin"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.db.Exec("INSERT INTO sessions VALUES(?,?,?)", hash("admin"), "admin", time.Now().Unix()+3600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec("INSERT INTO accounts VALUES('reader',x'00','desktop')"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec("INSERT INTO sessions VALUES(?,?,?)", hash("reader"), "reader", time.Now().Unix()+3600); err != nil {
		t.Fatal(err)
	}
	f := &errorFixture{
		project: "desktop",
		hub:     h,
		now:     time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
		handler: h.Handler(),
	}
	h.clock = func() time.Time { return f.now }
	for _, p := range h.projects {
		p.gateway.reportNow = func() time.Time { return f.now }
	}
	f.server = h.projects["desktop"].gateway
	return f, key
}

func mintSSOToken(t *testing.T, key *rsa.PrivateKey, now time.Time, sub, name string) string {
	t.Helper()
	claims := reportClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "https://sso.example.test",
			Subject:   sub,
			Audience:  jwt.ClaimStrings{"telemetry"},
			IssuedAt:  jwt.NewNumericDate(now.Add(-time.Minute)),
			ExpiresAt: jwt.NewNumericDate(now.Add(10 * time.Minute)),
		},
		Scope: "telemetry",
		Name:  name,
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["typ"] = "at+jwt"
	signed, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestFeedbackWaitBuckets(t *testing.T) {
	f, _ := newSSOEnv(t)
	for i := 0; i < 26; i++ {
		hours := []int{0, 24, 72, 168, 192}
		created := f.now.Add(-time.Duration(hours[min(i, 4)]) * time.Hour)
		status, project := "open", "desktop"
		if i == 24 {
			status = "closed"
		}
		if i == 25 {
			project = "mobile"
		}
		if _, err := f.hub.db.Exec(`INSERT INTO feedback(project_id,id,created_at,category,content,contact,status,account_issuer,account_subject,account_name)
 VALUES(?,?,?,'bug','sample','',?,'','','')`, project, fmt.Sprintf("%032x", i), created.UnixMilli(), status); err != nil {
			t.Fatal(err)
		}
	}
	get := func(query string) feedback.Page {
		t.Helper()
		raw := checkDesktopResponse(t, f.request("GET", "/admin/feedback?"+query, "", "admin"), 200)
		var page feedback.Page
		if err := json.Unmarshal([]byte(raw), &page); err != nil {
			t.Fatal(err)
		}
		return page
	}
	for _, query := range []string{"page=2", "status=open&pending=bug:3"} {
		page := get(query)
		if len(page.Pending) != 4 {
			t.Fatal(page.Pending)
		}
		for age, want := range []int{1, 1, 1, 21} {
			if page.Pending[age] != (feedback.PendingBucket{Category: "bug", Age: age, Count: want}) {
				t.Fatal(page.Pending)
			}
		}
	}
	page := get("pending=bug:3")
	if page.Total != 21 || len(page.Items) != 20 || page.Items[0].Created != f.now.Add(-192*time.Hour).UnixMilli() ||
		get("pending=bug:3&page=2").Items[0].Created != f.now.Add(-168*time.Hour).UnixMilli() ||
		len(get("status=closed").Pending) != 0 || len(get("category=feature").Pending) != 0 {
		t.Fatal(page)
	}
	for _, q := range []string{"pending=bug:4", "pending=bug:", "pending=bug:3&status=planned", "pending=bug:2&category=feature"} {
		checkDesktopResponse(t, f.request("GET", "/admin/feedback?"+q, "", "admin"), 400)
	}
}

func TestDevicesInventoryP0(t *testing.T) {
	f, _ := newSSOEnv(t)
	db := f.hub.db

	sendProfile := func(project, deviceID string, payload map[string]any, at time.Time) {
		t.Helper()
		f.now = at
		raw, _ := json.Marshal(payload)
		checkDesktopResponse(t, f.request("POST", "/api/v1/profile", string(raw), "", func(r *http.Request) {
			r.Header.Set("X-Project-ID", project)
			r.Header.Set("X-Device-ID", deviceID)
		}), 204)
	}

	// 1. Error-only device must NOT appear in device inventory.
	errRaw := strings.Replace(contract(t, "client"), "1797060720000", fmt.Sprint(f.now.UnixMilli()), 1)
	checkDesktopResponse(t, f.request("POST", "/api/v1/events", errRaw, "", func(r *http.Request) {
		r.Header.Set("X-Project-ID", "desktop")
		r.Header.Set("X-Device-ID", "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee")
	}), 204)

	// 2. Old retained profile (60 days ago, still within 90d retention).
	baseTime := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	sendProfile("desktop", "00000000000000000000000000000001", map[string]any{
		"deploymentMode": "desktop_bundled", "channel": "stable", "version": "0.5.9",
		"os": "darwin", "osVersion": "24.3.0", "arch": "arm64",
	}, baseTime.AddDate(0, 0, -60))

	// 3. 23 matching Windows 10.0.26100 + Desktop 0.6.2 + x64 records at exact same timestamp.
	sameTime := baseTime.Add(-2 * time.Hour)
	for i := 1; i <= 23; i++ {
		devID := fmt.Sprintf("aa%030x", i)
		payload := map[string]any{
			"deploymentMode": "desktop_bundled",
			"channel":        "stable",
			"version":        "0.6.2",
			"os":             "win32",
			"osVersion":      "10.0.26100",
			"arch":           "x64",
		}
		if i%2 == 0 {
			payload["hardware"] = map[string]any{"manufacturer": "Dell", "model": "XPS 15", "memoryGB": 32}
		}
		if i == 1 {
			// App version 0.6.3 with component desktop 0.6.2 -> verify distinct matching.
			payload["version"] = "0.6.3"
			payload["components"] = map[string]string{"desktop": "0.6.2"}
		}
		sendProfile("desktop", devID, payload, sameTime)
	}

	// 4. Same installation ID on mobile project -> separate row, no desktop fallback.
	sendProfile("mobile", "00000000000000000000000000000001", map[string]any{
		"deploymentMode": "mobile", "channel": "beta", "version": "0.6.2",
		"os": "android", "osVersion": "15", "arch": "unknown",
	}, baseTime.Add(-30*time.Minute))

	// 5. Upgrade an installation: must keep 1 row with latest version.
	upgradeDev := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	sendProfile("desktop", upgradeDev, map[string]any{
		"deploymentMode": "desktop_bundled", "channel": "stable", "version": "0.6.1",
		"os": "win32", "osVersion": "10.0.22631", "arch": "x64",
	}, baseTime.Add(-48*time.Hour))
	sendProfile("desktop", upgradeDev, map[string]any{
		"deploymentMode": "desktop_bundled", "channel": "stable", "version": "0.6.2",
		"os": "win32", "osVersion": "10.0.22631", "arch": "x64",
	}, baseTime.Add(-1*time.Hour))

	f.now = baseTime

	// Security checks: missing project header without scope=all -> 403; reader scope=all -> 403; invalid params -> 400.
	checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices", "", "admin", func(r *http.Request) {
		r.Header.Del("X-Project-ID")
	}), 403)
	checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices?scope=all", "", "reader", func(r *http.Request) {
		r.Header.Del("X-Project-ID")
	}), 403)
	checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices?departmentId=D10", "", "reader"), 403)
	checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices?scope=all", "", "admin"), 400) // X-Project-ID + scope=all
	checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices?unknown=1", "", "admin"), 400)
	checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices?days=7&from=100", "", "admin"), 400)
	checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices?from=200&to=100", "", "admin"), 400)

	// Read-only queries must NOT write to catalog.
	beforeChanges := count(t, db, "SELECT total_changes()")

	// Full scope=all returns 1 (60d old) + 23 (win32) + 1 (mobile) + 1 (upgraded) = 26.
	allBody := checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices?scope=all&pageSize=100", "", "admin", func(r *http.Request) {
		r.Header.Del("X-Project-ID")
	}), 200)
	var allPage profile.DevicePage
	if err := json.Unmarshal([]byte(allBody), &allPage); err != nil {
		t.Fatal(err)
	}
	if allPage.Total != 26 || len(allPage.Items) != 26 {
		t.Fatalf("expected 26 total devices, got %d / %d", allPage.Total, len(allPage.Items))
	}
	wantBins := map[string]int{"win32/0.6.2": 24, "darwin/0.5.9": 1, "android/": 1}
	for _, bin := range allPage.Summary.DesktopByOS {
		key := bin.Key + "/" + bin.Value
		if wantBins[key] != bin.Devices {
			t.Fatalf("unexpected Desktop distribution: %+v", bin)
		}
		delete(wantBins, key)
	}
	if len(wantBins) != 0 {
		t.Fatalf("missing Desktop bins: %v", wantBins)
	}
	// Never expose full 64-char sha256 digest!
	for _, it := range allPage.Items {
		if len(it.InstallationID) != 12 {
			t.Fatalf("expected 12-char short installationId, got %q", it.InstallationID)
		}
		if it.ProjectID == "mobile" && it.DesktopVersion != "" {
			t.Fatalf("mobile project should not fallback desktopVersion, got %q", it.DesktopVersion)
		}
	}

	// Deterministic pagination over 23 identical-timestamp Windows 10.0.26100 + Desktop 0.6.2 + x64 records.
	query := "/admin/profiles/devices?scope=all&os=win32&osVersion=10.0.26&desktopVersion=0.6.2&arch=x64&pageSize=20"
	p1Raw := checkDesktopResponse(t, f.request("GET", query+"&page=1", "", "admin", func(r *http.Request) { r.Header.Del("X-Project-ID") }), 200)
	p2Raw := checkDesktopResponse(t, f.request("GET", query+"&page=2", "", "admin", func(r *http.Request) { r.Header.Del("X-Project-ID") }), 200)
	var p1, p2 profile.DevicePage
	_ = json.Unmarshal([]byte(p1Raw), &p1)
	_ = json.Unmarshal([]byte(p2Raw), &p2)
	if p1.Total != 23 || p2.Total != 23 || len(p1.Items) != 20 || len(p2.Items) != 3 {
		t.Fatalf("pagination mismatch: p1=%d/%d p2=%d/%d", len(p1.Items), p1.Total, len(p2.Items), p2.Total)
	}
	seenIDs := map[string]bool{}
	for _, it := range append(p1.Items, p2.Items...) {
		if seenIDs[it.InstallationID] {
			t.Fatalf("duplicate device across pages: %s", it.InstallationID)
		}
		seenIDs[it.InstallationID] = true
	}
	if len(seenIDs) != 23 {
		t.Fatalf("expected 23 unique devices across pages, got %d", len(seenIDs))
	}
	if p1.Summary.Total != 23 || p2.Summary.Total != 23 {
		t.Fatalf("summary changed across pages: %+v vs %+v", p1.Summary, p2.Summary)
	}
	for _, page := range []profile.DevicePage{p1, p2} {
		bins := page.Summary.DesktopByOS
		if len(bins) != 1 || bins[0] != (profile.Bin{Key: "win32", Value: "0.6.2", Devices: 23}) {
			t.Fatalf("expected 23 matching installations across all pages: %+v", bins)
		}
	}

	// App version vs Desktop component version filtering.
	compRaw := checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices?version=0.6.3&desktopVersion=0.6.2", "", "admin"), 200)
	var compPage profile.DevicePage
	_ = json.Unmarshal([]byte(compRaw), &compPage)
	if compPage.Total != 1 || compPage.Items[0].Version != "0.6.3" || compPage.Items[0].DesktopVersion != "0.6.2" {
		t.Fatalf("component version filter mismatch: %+v", compPage)
	}

	// Overview 7-day device count must match 7-day device inventory for desktop.
	ovRaw := checkDesktopResponse(t, f.request("GET", "/admin/overview", "", "admin"), 200)
	var ov map[string]int
	_ = json.Unmarshal([]byte(ovRaw), &ov)
	d7Raw := checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices?days=7", "", "admin"), 200)
	var d7 profile.DevicePage
	_ = json.Unmarshal([]byte(d7Raw), &d7)
	if ov["devices"] != d7.Total || d7.Total != 24 {
		t.Fatalf("overview=%d vs devices(7d)=%d (expected 24)", ov["devices"], d7.Total)
	}

	// Half-open [from, to) interval: exact boundary match on from, exclude on to.
	exactFrom := fmt.Sprintf("/admin/profiles/devices?from=%d&to=%d", sameTime.UnixMilli(), sameTime.UnixMilli()+1)
	var exactPage profile.DevicePage
	_ = json.Unmarshal([]byte(checkDesktopResponse(t, f.request("GET", exactFrom, "", "admin"), 200)), &exactPage)
	if exactPage.Total != 23 {
		t.Fatalf("expected 23 in [sameTime, sameTime+1), got %d", exactPage.Total)
	}
	exclTo := fmt.Sprintf("/admin/profiles/devices?from=%d&to=%d", sameTime.UnixMilli()-1000, sameTime.UnixMilli())
	var exclPage profile.DevicePage
	_ = json.Unmarshal([]byte(checkDesktopResponse(t, f.request("GET", exclTo, "", "admin"), 200)), &exclPage)
	if exclPage.Total != 0 {
		t.Fatalf("expected 0 when to==sameTime (exclusive), got %d", exclPage.Total)
	}

	// Prefix search returns matching installation(s); missing desktopVersion filters mobile.
	firstID := allPage.Items[0].InstallationID
	var prefPage profile.DevicePage
	_ = json.Unmarshal([]byte(checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices?scope=all&prefix="+firstID[:6], "", "admin", func(r *http.Request) {
		r.Header.Del("X-Project-ID")
	}), 200)), &prefPage)
	if prefPage.Total < 1 || !strings.HasPrefix(prefPage.Items[0].InstallationID, firstID[:6]) {
		t.Fatalf("prefix search mismatch: %+v", prefPage)
	}
	var missPage profile.DevicePage
	_ = json.Unmarshal([]byte(checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices?scope=all&desktopVersion=__missing__", "", "admin", func(r *http.Request) {
		r.Header.Del("X-Project-ID")
	}), 200)), &missPage)
	if missPage.Total != 1 || missPage.Items[0].ProjectID != "mobile" {
		t.Fatalf("expected 1 mobile device missing desktopVersion, got %+v", missPage)
	}
	// Read-only member: sees desktop devices, hardware identifying fields stripped, no org fields.
	readerRaw := checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices?pageSize=50", "", "reader"), 200)
	var readerPage profile.DevicePage
	if err := json.Unmarshal([]byte(readerRaw), &readerPage); err != nil || len(readerPage.Summary.DesktopByOS) != 2 {
		t.Fatalf("unexpected reader bins: %+v, %v", readerPage.Summary.DesktopByOS, err)
	}
	for _, bin := range readerPage.Summary.DesktopByOS {
		if bin.Key == "android" {
			t.Fatal("mobile installation counted in desktop chart")
		}
	}
	if strings.Contains(readerRaw, "Dell") || strings.Contains(readerRaw, "XPS 15") || strings.Contains(readerRaw, "boundUsers") {
		t.Fatalf("identifying hardware or org data leaked to reader: %s", readerRaw)
	}

	if count(t, db, "SELECT total_changes()") != beforeChanges {
		t.Fatal("device read queries caused catalog writes")
	}

	// Paused project still exposes retained profiles.
	checkDesktopResponse(t, f.request("PUT", "/admin/projects/mobile", `{"enabled":false}`, "admin"), 200)
	var pausedPage profile.DevicePage
	_ = json.Unmarshal([]byte(checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices", "", "admin", func(r *http.Request) {
		r.Header.Set("X-Project-ID", "mobile")
	}), 200)), &pausedPage)
	if pausedPage.Total != 1 {
		t.Fatalf("paused project should remain queryable, got %+v", pausedPage)
	}

	// More versions than the chart palette can display. The long tail and
	// unreported versions must remain distinct, and all system totals must match.
	for i := 0; i < 8; i++ {
		sendProfile("desktop", fmt.Sprintf("cd%030x", i), map[string]any{
			"deploymentMode": "desktop_bundled", "channel": "stable", "version": fmt.Sprintf("1.0.%d", i),
			"os": "linux", "osVersion": "6.11.0", "arch": "x64",
		}, baseTime)
	}
	raw := checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices?scope=all", "", "admin", func(r *http.Request) {
		r.Header.Del("X-Project-ID")
	}), 200)
	var chart profile.DevicePage
	if err := json.Unmarshal([]byte(raw), &chart); err != nil {
		t.Fatal(err)
	}
	totals, buckets := map[string]int{}, map[string]int{}
	for _, b := range chart.Summary.DesktopByOS {
		totals[b.Key] += b.Devices
		buckets[b.Value] += b.Devices
	}
	if len(buckets) != 7 || buckets["other"] != 5 || buckets[""] != 1 {
		t.Fatalf("unexpected rollup: %v", buckets)
	}
	for _, system := range chart.Summary.Systems {
		if totals[system.Key] != system.Devices {
			t.Fatalf("incorrect total for %s: %v", system.Key, totals)
		}
	}
}

func TestVersionQualityP1(t *testing.T) {
	f, _ := newSSOEnv(t)
	day1 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	day2 := day1.AddDate(0, 0, 1)
	day3 := day1.AddDate(0, 0, 2)
	queryNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	// Set version_history_since to 2026-12-20 so 7d window (2026-12-18..2026-12-24) crosses it -> incomplete=true.
	if _, err := f.hub.db.Exec("UPDATE catalog_meta SET value='2026-12-20' WHERE key='version_history_since'"); err != nil {
		t.Fatal(err)
	}

	sendProfile := func(dev, ver string, at time.Time) {
		f.now = at
		raw := fmt.Sprintf(`{"deploymentMode":"desktop_bundled","channel":"stable","version":%q,"os":"darwin","osVersion":"24.3.0","arch":"arm64"}`, ver)
		checkDesktopResponse(t, f.request("POST", "/api/v1/profile", raw, "", func(r *http.Request) {
			r.Header.Set("X-Project-ID", "desktop")
			r.Header.Set("X-Device-ID", dev)
		}), 204)
	}

	// Same installation reports 0.6.1 on 3 days, then upgrades to 0.6.2 on day3.
	dev1 := "11111111111111111111111111111111"
	sendProfile(dev1, "0.6.1", day1)
	sendProfile(dev1, "0.6.1", day2)
	sendProfile(dev1, "0.6.1", day3)
	sendProfile(dev1, "0.6.2", day3.Add(2*time.Hour))

	// Same installation triggers 2 distinct issues totaling 5 events + 1 duplicate retry on 0.6.2,
	// plus 1 error on 0.6.0 (which has NO profile reports).
	sendErr := func(evID, dev, ver, code string, at time.Time) {
		f.now = at
		raw := fmt.Sprintf(`{"eventId":%q,"occurredAt":%d,"version":%q,"buildId":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","os":"darwin","arch":"arm64","deploymentMode":"desktop_bundled","process":"main","error":{"module":"updates","action":"verify-package","code":%q,"severity":"error","type":"Error","frames":[]}}`,
			evID, at.UnixMilli(), ver, code)
		checkDesktopResponse(t, f.request("POST", "/api/v1/events", raw, "", func(r *http.Request) {
			r.Header.Set("X-Project-ID", "desktop")
			r.Header.Set("X-Device-ID", dev)
		}), 204)
	}
	for i := 1; i <= 3; i++ {
		sendErr(fmt.Sprintf("%032x", i), dev1, "0.6.2", "UPDATE_CHECKSUM_MISMATCH", day3.Add(time.Duration(i)*time.Minute))
	}
	for i := 4; i <= 5; i++ {
		sendErr(fmt.Sprintf("%032x", i), dev1, "0.6.2", "TIMEOUT", day3.Add(time.Duration(i)*time.Minute))
	}
	// Duplicate retry of event 1.
	sendErr(fmt.Sprintf("%032x", 1), dev1, "0.6.2", "UPDATE_CHECKSUM_MISMATCH", day3.Add(time.Minute))
	// Error-only version 0.6.0.
	sendErr(fmt.Sprintf("%032x", 99), "22222222222222222222222222222222", "0.6.0", "OPERATION_FAILED", day2)

	// Startup validation rejections.
	f.now = queryNow
	sendUsage := func(dev, body string, code int) {
		t.Helper()
		checkDesktopResponse(t, f.request("POST", "/api/v1/usage", body, "", func(r *http.Request) {
			r.Header.Set("X-Project-ID", "desktop")
			r.Header.Set("X-Device-ID", dev)
		}), code)
	}
	for _, badStartup := range []string{
		`{"0.6.2":{"attempts":2,"ready":3}}`,                                  // ready > attempts
		`{"0.6.2":{"attempts":-1,"ready":0}}`,                                 // negative
		`{"0.6.2":{"attempts":2}}`,                                            // missing ready
		`{"badver":{"attempts":1,"ready":1}}`,                                 // invalid version
		`{"0.6.2":{"attempts":1,"ready":1},"0.6.2":{"attempts":1,"ready":1}}`, // duplicate version key
	} {
		body := fmt.Sprintf(`{"day":"2026-12-23","deploymentMode":"desktop_bundled","version":"0.6.2","os":"darwin","launches":1,"durationBucket":"5-30m","startupByVersion":%s}`, badStartup)
		sendUsage("33333333333333333333333333333333", body, 400)
	}

	// Paired startup samples:
	// Sample 1 (dev1): 0.6.2 has 1/1, 0.6.1 has 0/0 (denominator 0 -> dash).
	sendUsage(dev1, `{"day":"2026-12-22","deploymentMode":"desktop_bundled","version":"0.6.2","os":"darwin","launches":2,"durationBucket":"5-30m","startupByVersion":{"0.6.2":{"attempts":1,"ready":1},"0.6.1":{"attempts":0,"ready":0}}}`, 204)
	// Retry of exact same day/device must NOT double-count!
	sendUsage(dev1, `{"day":"2026-12-22","deploymentMode":"desktop_bundled","version":"0.6.2","os":"darwin","launches":2,"durationBucket":"5-30m","startupByVersion":{"0.6.2":{"attempts":1,"ready":1}}}`, 204)
	// Sample 2 (dev2): 0.6.2 has 1/9 -> combined 0.6.2 = 2/10 (20.0%!), 0.6.3 has 0/3 (0.0%).
	sendUsage("44444444444444444444444444444444", `{"day":"2026-12-23","deploymentMode":"desktop_bundled","version":"0.6.2","os":"darwin","launches":1,"durationBucket":"5-30m","startupByVersion":{"0.6.2":{"attempts":9,"ready":1},"0.6.3":{"attempts":3,"ready":0}}}`, 204)
	// Legacy client without startupByVersion on 0.5.9 -> accepted, excluded from startup rate!
	sendUsage("55555555555555555555555555555555", `{"day":"2026-12-23","deploymentMode":"desktop_bundled","version":"0.5.9","os":"darwin","launches":5,"durationBucket":"5-30m"}`, 204)

	raw := checkDesktopResponse(t, f.request("GET", "/admin/versions/quality?days=7", "", "admin"), 200)
	if strings.Contains(strings.ToLower(raw), "errorrate") {
		t.Fatalf("device error rate must NOT appear in response: %s", raw)
	}
	var resp versionQualityResponse
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Period.ActiveInstallationsIncomplete {
		t.Fatalf("expected activeInstallationsIncomplete=true, got %+v", resp.Period)
	}
	if resp.Totals.ActiveInstallations != 1 {
		t.Fatalf("expected cross-version deduplicated activeInstallations=1, got %d", resp.Totals.ActiveInstallations)
	}
	byVer := map[string]versionQualityRow{}
	for _, r := range resp.Items {
		byVer[r.Version] = r
	}
	r61 := byVer["0.6.1"]
	if r61.ActiveInstallations != 1 || r61.StartupAttempts == nil || *r61.StartupAttempts != 0 || *r61.StartupReady != 0 {
		t.Fatalf("unexpected 0.6.1 row: %+v", r61)
	}
	r62 := byVer["0.6.2"]
	if r62.ActiveInstallations != 1 || r62.Events != 5 || r62.AffectedInstallations != 1 {
		t.Fatalf("unexpected 0.6.2 counts: %+v", r62)
	}
	if r62.StartupAttempts == nil || *r62.StartupAttempts != 10 || *r62.StartupReady != 2 {
		t.Fatalf("expected 0.6.2 startup 2/10, got %+v", r62)
	}
	r63 := byVer["0.6.3"]
	if r63.StartupAttempts == nil || *r63.StartupAttempts != 3 || *r63.StartupReady != 0 {
		t.Fatalf("expected 0.6.3 startup 0/3, got %+v", r63)
	}
	r60, ok := byVer["0.6.0"]
	if !ok || r60.Events != 1 || r60.HasProfileData || r60.StartupAttempts != nil {
		t.Fatalf("expected error-only 0.6.0 preserved with nil startup, got %+v", r60)
	}
	// Legacy 0.5.9 had only anonymous launches (no profile, no errors, no startupByVersion).
	if _, exists := byVer["0.5.9"]; exists {
		t.Fatalf("legacy launches-only version should not have fake startup counts")
	}

	// Issues drilldown with exact [fromMs, toMs) + version matches 5 events and 1 affected device.
	issuesURL := fmt.Sprintf("/admin/issues?version=0.6.2&from=%d&to=%d", resp.Period.FromMs, resp.Period.ToMs)
	issuesRaw := checkDesktopResponse(t, f.request("GET", issuesURL, "", "admin"), 200)
	if !strings.Contains(issuesRaw, `"events":5`) || !strings.Contains(issuesRaw, `"devices":1`) {
		t.Fatalf("issues drilldown mismatch: %s", issuesRaw)
	}
	// Reader can also query version quality for authorized project.
	checkDesktopResponse(t, f.request("GET", "/admin/versions/quality?days=7", "", "reader"), 200)
	// Clean removes expired version_seen after 91 days and usage_startup_daily after 181 days.
	if err := f.hub.Clean(t.Context(), queryNow.AddDate(0, 0, 91)); err != nil {
		t.Fatal(err)
	}
	if count(t, f.hub.db, "SELECT count(*) FROM client_profile_version_seen") != 0 {
		t.Fatal("client_profile_version_seen retention failed")
	}
	if err := f.hub.Clean(t.Context(), queryNow.AddDate(0, 0, 181)); err != nil {
		t.Fatal(err)
	}
	if count(t, f.hub.db, "SELECT count(*) FROM usage_startup_daily") != 0 {
		t.Fatal("usage_startup_daily retention failed")
	}
}

func TestDesktopIdentityBinding(t *testing.T) {
	f, key := newSSOEnv(t)
	f.enableBinding(key)
	db, issuer := f.hub.db, f.hub.cfg.SSOIssuer
	const users = "user_id,name,department_id,sso_subject,status\n1,A,D,one,active\n002,B,D,two,active\n003,C,D,three,inactive\n"
	roster := func(csv string) {
		t.Helper()
		res, err := org.Import(t.Context(), db, "admin", issuer, "commit", "department_id,parent_id,name\nD,,Team\nE,,Other\n", csv, f.now)
		if err != nil || !res.Committed {
			t.Fatal(err, res.Errors)
		}
	}
	roster(users)
	device := func(r *http.Request) { r.Header.Set("X-Device-ID", strings.Repeat("a", 32)) }
	signed := func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+mintSSOToken(t, key, f.now, "two", "B"))
	}
	post := func(body string, want int, headers ...func(*http.Request)) {
		t.Helper()
		rec := f.request("POST", "/api/v1/org/binding", body, "", append([]func(*http.Request){device}, headers...)...)
		if checkDesktopResponse(t, rec, want) != "" && want == 204 {
			t.Fatal("staff number lookup leaked a result")
		}
	}
	bind := func(id any, want int) {
		t.Helper()
		raw := f.bindingToken(t, key, jwt.MapClaims{"staffno": id}, "")
		post("", want, func(r *http.Request) { r.Header.Set("Authorization", "DesktopIdentity "+raw) })
	}
	post(`{"staffno":"1"}`, 400)
	post(`{"staffno":"1"}`, 400, signed)
	for _, id := range []any{"one", "003", "2", 1, nil} {
		bind(id, 403)
	}
	bind("1", 409)
	report := strings.Replace(contract(t, "profile"), "{", `{"deviceName":"Desk",`, 1)
	checkDesktopResponse(t, f.request("POST", "/api/v1/profile", report, "", device), 204)
	if _, err := db.Exec(`INSERT INTO installation_binding(project_id,device_hash,sso_issuer,sso_subject,source,bound_at)
 VALUES('desktop',?,?,'one','staffno',?)`, org.DeviceDigest("desktop", strings.Repeat("a", 32)), issuer, f.now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	f.hub.cfg.SSOPublicKey = nil
	f.now = f.now.Add(time.Millisecond)
	bind("1", 204)
	bind("1", 204)
	f.now = f.now.Add(time.Millisecond)
	bind("002", 204)
	bind("003", 403)
	// Late anonymous events span the switch, the source upgrade and the pre-binding gap.
	event := func(seq int, at int64) {
		t.Helper()
		raw := strings.Replace(contract(t, "client"), "1797060720000", fmt.Sprint(at), 1)
		raw = strings.Replace(raw, strings.Repeat("0", 31)+"1", fmt.Sprintf("%032x", seq), 1)
		checkDesktopResponse(t, f.request("POST", collectPath, raw, "", device), 204)
	}
	for i := range 4 {
		event(i+1, f.now.UnixMilli()-int64(i))
	}
	id := f.page(t, "").Items[0].ID
	events := f.detail(t, id).Events
	for i, want := range []string{"002:B", "1:A", "1:A", ":"} {
		e := events[i]
		link := e.DeviceLink
		if link == nil || link.UserID+":"+link.UserName != want || link.DeviceName != "Desk" || e.AuthMode != "anonymous" || e.Account != nil {
			t.Fatalf("sample %d: %+v, link %+v", i, e, e.DeviceLink)
		}
	}
	view := checkDesktopResponse(t, f.request("GET", issuesPath+"/"+id, "", "reader"), 200)
	if !strings.Contains(view, "deviceLink") || strings.Contains(view, "deviceName") || strings.Contains(view, "userId") || strings.Contains(view, "userName") {
		t.Fatal(view)
	}
	f.hub.cfg.SSOPublicKey = &key.PublicKey
	page := checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices?departmentId=D", "", "admin"), 200)
	if !strings.Contains(page, `"userId":"002"`) || count(t, db, "SELECT count(*) FROM installation_binding WHERE source='staffno' AND unbound_at IS NOT NULL") != 1 {
		t.Fatal("expected one account switch and a matched device")
	}
	usage := `{"batchId":"00000000000000000000000000000011","day":"2026-12-24","deploymentMode":"desktop_bundled","version":"0.6.2","os":"win32","osVersion":"10","arch":"x64","supportedFeatures":["kanban"]}`
	checkDesktopResponse(t, f.request("POST", "/api/v1/org/usage", usage, "", device, signed), 403)
	f.now = f.now.Add(time.Second)
	roster(users)
	moved := strings.Replace(users, "B,D", "B,E", 1)
	roster(moved)
	bind("002", 204)
	if f.detail(t, id).Events[0].DeviceLink.UserID != "002" || count(t, db, "SELECT count(*) FROM org_user_history WHERE user_id='002'") != 2 {
		t.Fatal("department transfer lost attribution or history")
	}
	f.now = f.now.Add(time.Second)
	roster(strings.Replace(moved, "B,E", "New,E", 1))
	bind("003", 403)
	if count(t, db, "SELECT count(*) FROM installation_binding") != 3 {
		t.Fatal("failed switch or retry changed history")
	}
	f.now = f.now.Add(time.Second)
	bind("002", 204)
	bind("002", 204)
	event(5, f.now.UnixMilli())
	events = f.detail(t, id).Events
	if events[0].DeviceLink.UserName != "New" || events[1].DeviceLink.UserID != "" || count(t, db, "SELECT count(*) FROM installation_binding") != 4 {
		t.Fatal("rename did not open exactly one new interval or relabeled an old event")
	}
	post("", 200, signed)
	bind("1", 403)
	checkDesktopResponse(t, f.request("POST", "/api/v1/org/usage", usage, "", device, signed), 204)
}

func TestRosterBindingHistory(t *testing.T) {
	for _, source := range []string{"staffno", "id_token", "sso"} {
		t.Run(source, func(t *testing.T) {
			f, _ := newSSOEnv(t)
			db := f.hub.db
			apply := func(mode, rows string, valid bool) {
				t.Helper()
				res, err := org.Import(t.Context(), db, "admin", "issuer", mode, "department_id,parent_id,name\nD,,Team\n",
					"user_id,name,department_id,sso_subject,status\n"+rows, f.now)
				if err != nil || res.Valid != valid || res.Committed != (valid && mode == "commit") ||
					(!valid && (len(res.Errors) != 1 || res.Errors[0].Field != "sso_subject")) {
					t.Fatal(err, res)
				}
			}
			apply("commit", "1,A,D,one,active\n2,B,D,two,active", true)
			if _, err := db.Exec(`INSERT INTO installation_binding(project_id,device_hash,sso_issuer,sso_subject,source,bound_at)
 VALUES('desktop',x'01','issuer','one',?,1)`, source); err != nil {
				t.Fatal(err)
			}
			for _, mode := range []string{"preview", "commit"} {
				apply(mode, "1,A,D,two,active\n2,B,D,one,active", source == "sso")
			}
			if source == "sso" {
				return
			}
			if count(t, db, "SELECT count(*) FROM org_user WHERE id='1' AND sso_subject='one'") != 1 {
				t.Fatal("partial import")
			}
			if _, err := db.Exec("UPDATE installation_binding SET unbound_at=2"); err != nil {
				t.Fatal(err)
			}
			apply("commit", "1,A,D,three,active", true)
			for _, mode := range []string{"preview", "commit"} {
				apply(mode, "2,B,D,one,active", false)
			}
		})
	}
}

func TestOrganizationAndDepartmentHeatmapP1P2(t *testing.T) {
	f, key := newSSOEnv(t)
	t0 := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	f.now = t0

	postImport := func(mode, depts, users string, want int) org.ImportResult {
		t.Helper()
		body, _ := json.Marshal(map[string]string{
			"mode": mode, "departmentsCsv": depts, "usersCsv": users,
		})
		raw := checkDesktopResponse(t, f.request("POST", "/admin/org/import", string(body), "admin"), want)
		var out org.ImportResult
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// 1. Reader cannot access any /admin/org/* endpoint.
	for _, path := range []string{"/admin/org/departments", "/admin/org/users?scope=all", "/admin/org/usage/matrix?scope=all"} {
		checkDesktopResponse(t, f.request("GET", path, "", "reader", func(r *http.Request) { r.Header.Del("X-Project-ID") }), 403)
	}

	// 2. Reject invalid CSV (cycle + missing dept + duplicate SSO) without polluting DB.
	badRes := postImport("commit",
		"department_id,parent_id,name\nC1,C2,Cycle1\nC2,C1,Cycle2\n",
		"user_id,name,department_id,sso_subject,status\nU99,Test,MISSING,dup-sub,active\nU98,Test2,C1,dup-sub,active\n",
		400)
	if badRes.Valid || badRes.Committed || len(badRes.Errors) < 3 {
		t.Fatalf("expected validation errors, got %+v", badRes)
	}
	if count(t, f.hub.db, "SELECT count(*) FROM org_department") != 0 {
		t.Fatal("failed import polluted org_department")
	}

	// 3. Binding BEFORE roster import is preserved as unmatched until roster arrives.
	devEarly := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1"
	tok1 := mintSSOToken(t, key, t0, "emp-01", "林青")
	// Only the two identifiers in the headers are accepted. No legacy payload.
	for _, body := range []string{`{"consent":true}`, `{"userId":"U01"}`, `{}`, "null"} {
		checkDesktopResponse(t, f.request("POST", "/api/v1/org/binding", body, "", func(r *http.Request) {
			r.Header.Set("X-Device-ID", devEarly)
			r.Header.Set("Authorization", "Bearer "+tok1)
		}), 400)
	}
	checkDesktopResponse(t, f.request("POST", "/api/v1/org/binding?userId=U01", "", "", func(r *http.Request) {
		r.Header.Set("X-Device-ID", devEarly)
		r.Header.Set("Authorization", "Bearer "+tok1)
	}), 400)
	// Reject unauthenticated binding.
	checkDesktopResponse(t, f.request("POST", "/api/v1/org/binding", "", "", func(r *http.Request) {
		r.Header.Set("X-Project-ID", "desktop")
		r.Header.Set("X-Device-ID", devEarly)
	}), 401)
	bindRaw := checkDesktopResponse(t, f.request("POST", "/api/v1/org/binding", "", "", func(r *http.Request) {
		r.Header.Del("Content-Type")
		r.Header.Set("X-Project-ID", "desktop")
		r.Header.Set("X-Device-ID", devEarly)
		r.Header.Set("Authorization", "Bearer "+tok1)
	}), 200)
	if !strings.Contains(bindRaw, `"bound":true,"matched":false`) {
		t.Fatalf("expected early unmatched binding, got %s", bindRaw)
	}

	// 4. Import valid hierarchy with two same-named users ("林青") and verify idempotent re-import.
	deptsCSV := "department_id,parent_id,name\nD10,,研发中心\nD11,D10,客户端组\nD12,D10,平台组\nD20,,运营部\n"
	usersCSV := "user_id,name,department_id,sso_subject,status\nU01,林青,D11,emp-01,active\nU02,林青,D12,emp-02,active\nU03,顾远,D20,emp-03,active\nU04,宋禾,D20,emp-04,active\n"
	prev := postImport("preview", deptsCSV, usersCSV, 200)
	if !prev.Valid || prev.Committed || prev.Summary.DepartmentsAdded != 4 || prev.Summary.UsersAdded != 4 {
		t.Fatalf("unexpected preview: %+v", prev)
	}
	comm := postImport("commit", deptsCSV, usersCSV, 200)
	if !comm.Valid || !comm.Committed {
		t.Fatalf("unexpected commit: %+v", comm)
	}
	reimport := postImport("commit", deptsCSV, usersCSV, 200)
	if reimport.Summary.UsersAdded != 0 || reimport.Summary.UsersUnchanged != 4 || count(t, f.hub.db, "SELECT count(*) FROM org_user_history") != 4 {
		t.Fatalf("re-import was not idempotent: %+v", reimport)
	}
	// Audit log must record import counts, NOT raw CSV text.
	auditRaw := checkDesktopResponse(t, f.request("GET", "/admin/audit", "", "admin"), 200)
	if !strings.Contains(auditRaw, "org.import") || strings.Contains(auditRaw, "emp-01") {
		t.Fatalf("audit check failed: %s", auditRaw)
	}

	// 5. Same person (U01) has 2 Windows devices + 1 unbound Windows device.
	dev2 := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa2"
	devUnbound := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa3"
	for _, dev := range []string{devEarly, dev2, devUnbound} {
		raw := `{"deploymentMode":"desktop_bundled","channel":"stable","version":"0.6.2","os":"win32","osVersion":"10.0.26100","arch":"x64"}`
		checkDesktopResponse(t, f.request("POST", "/api/v1/profile", raw, "", func(r *http.Request) {
			r.Header.Set("X-Project-ID", "desktop")
			r.Header.Set("X-Device-ID", dev)
		}), 204)
	}
	// Bind second device to U01.
	checkDesktopResponse(t, f.request("POST", "/api/v1/org/binding", "", "", func(r *http.Request) {
		r.Header.Set("X-Project-ID", "desktop")
		r.Header.Set("X-Device-ID", dev2)
		r.Header.Set("Authorization", "Bearer "+tok1)
	}), 200)

	// Verify 3 installations, 1 bound user, 1 unbound installation.
	winRaw := checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices?os=win32&osVersion=10.0.26100", "", "admin"), 200)
	var winPage profile.DevicePage
	_ = json.Unmarshal([]byte(winRaw), &winPage)
	if winPage.Total != 3 || *winPage.Summary.BoundUsers != 1 || *winPage.Summary.UnboundDevices != 1 {
		t.Fatalf("expected 3 devices / 1 bound user / 1 unbound, got %+v", winPage.Summary)
	}
	// Department filter D11 must return ONLY U01's 2 devices, NOT the unbound device!
	d11Raw := checkDesktopResponse(t, f.request("GET", "/admin/profiles/devices?departmentId=D11", "", "admin"), 200)
	var d11Page profile.DevicePage
	_ = json.Unmarshal([]byte(d11Raw), &d11Page)
	if d11Page.Total != 2 {
		t.Fatalf("expected 2 devices in D11, got %d", d11Page.Total)
	}

	// Two desktop profiles plus one mobile profile still count as one member.
	for i, subject := range []string{"emp-01", "emp-04"} {
		tok := mintSSOToken(t, key, t0, subject, "Test")
		headers := func(r *http.Request) {
			r.Header.Set("X-Project-ID", "mobile")
			r.Header.Set("X-Device-ID", fmt.Sprintf("%032x", 90+i))
		}
		checkDesktopResponse(t, f.request("POST", "/api/v1/profile", `{"deploymentMode":"mobile","channel":"beta","version":"0.6.2","os":"android","osVersion":"15","arch":"unknown"}`, "", headers), 204)
		checkDesktopResponse(t, f.request("POST", "/api/v1/org/binding", "", "", func(r *http.Request) {
			headers(r)
			r.Header.Set("Authorization", "Bearer "+tok)
		}), 200)
	}
	for _, test := range []struct {
		query                                          string
		total, devices, desktop, both, mobile, missing int
	}{
		{"scope=all&pageSize=1&page=2", 4, 4, 0, 1, 1, 2},
		{"scope=all&departmentId=D10", 2, 3, 0, 1, 0, 1},
		{"scope=all&hasProfile=no", 2, 0, 0, 0, 0, 2},
		{"os=win32", 1, 2, 1, 0, 0, 0},
	} {
		raw := checkDesktopResponse(t, f.request("GET", "/admin/org/users?"+test.query, "", "admin", func(r *http.Request) {
			if strings.Contains(test.query, "scope=all") {
				r.Header.Del("X-Project-ID")
			}
		}), 200)
		var p org.DirectoryPage
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			t.Fatal(err)
		}
		var desktop, both, mobile, missing int
		for _, row := range p.Summary.Coverage {
			desktop += row.DesktopOnly
			both += row.Both
			mobile += row.MobileOnly
			missing += row.NoProfile
			if row.Status != "active" || (row.Both > 0 && row.DepartmentID != "D11") {
				t.Fatal(row)
			}
		}
		if desktop != test.desktop || both != test.both || mobile != test.mobile || missing != test.missing || p.Total != test.total || p.Summary.MatchedDevices != test.devices {
			t.Fatalf("%s: %+v", test.query, p.Summary)
		}
	}

	// 6. Org usage P2: same user on 2 devices on 2026-12-18 uses work-panel 3 and 5 times -> 8 uses, 1 user, 1 active day.
	day18 := time.Date(2026, 12, 18, 23, 0, 0, 0, time.UTC)
	f.now = day18
	tok1d18 := mintSSOToken(t, key, day18, "emp-01", "林青")
	sendOrgUsage := func(dev, tok, body string, want int) {
		t.Helper()
		checkDesktopResponse(t, f.request("POST", "/api/v1/org/usage", body, "", func(r *http.Request) {
			r.Header.Set("X-Project-ID", "desktop")
			r.Header.Set("X-Device-ID", dev)
			r.Header.Set("Authorization", "Bearer "+tok)
		}), want)
	}
	batch1 := `{"batchId":"00000000000000000000000000000011","day":"2026-12-18","deploymentMode":"desktop_bundled","version":"0.6.2","desktopVersion":"0.6.2","os":"win32","osVersion":"10.0.26100","arch":"x64","supportedFeatures":["work-panel","kanban"],"features":{"work-panel":3,"kanban":0}}`
	batch2 := `{"batchId":"00000000000000000000000000000012","day":"2026-12-18","deploymentMode":"desktop_bundled","version":"0.6.2","desktopVersion":"0.6.2","os":"win32","osVersion":"10.0.26100","arch":"x64","supportedFeatures":["work-panel","kanban"],"features":{"work-panel":5,"kanban":0}}`
	sendOrgUsage(devEarly, tok1d18, batch1, 204)
	sendOrgUsage(devEarly, tok1d18, batch1, 204) // idempotent retry!
	sendOrgUsage(dev2, tok1d18, batch2, 204)
	// Must NOT pollute anonymous usage_daily.
	if count(t, f.hub.db, "SELECT count(*) FROM usage_daily") != 0 {
		t.Fatal("org usage wrote into anonymous usage_daily")
	}

	// U03 (1 of 2 members in D20) reports work-panel=4, kanban=0, omits plugins -> partial coverage in D20!
	dev3 := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa4"
	tok3 := mintSSOToken(t, key, day18, "emp-03", "顾远")
	checkDesktopResponse(t, f.request("POST", "/api/v1/org/binding", "", "", func(r *http.Request) {
		r.Header.Set("X-Project-ID", "desktop")
		r.Header.Set("X-Device-ID", dev3)
		r.Header.Set("Authorization", "Bearer "+tok3)
	}), 200)
	sendOrgUsage(dev3, tok3, `{"batchId":"00000000000000000000000000000013","day":"2026-12-18","deploymentMode":"desktop_bundled","version":"0.6.2","desktopVersion":"0.6.2","os":"win32","osVersion":"10.0.26100","arch":"x64","supportedFeatures":["work-panel","kanban"],"features":{"work-panel":4,"kanban":0}}`, 204)

	// 7. Transfer U01 from D11 to D12 on 2026-12-20; subsequent usage on 2026-12-21 goes to D12!
	day20 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	f.now = day20
	postImport("commit", "", "user_id,name,department_id,sso_subject,status\nU01,林青,D12,emp-01,active\n", 200)
	day21 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	f.now = day21
	tok1d21 := mintSSOToken(t, key, day21, "emp-01", "林青")
	sendOrgUsage(devEarly, tok1d21, `{"batchId":"00000000000000000000000000000014","day":"2026-12-21","deploymentMode":"desktop_bundled","version":"0.6.2","desktopVersion":"0.6.2","os":"win32","osVersion":"10.0.26100","arch":"x64","supportedFeatures":["work-panel","kanban"],"features":{"work-panel":6,"kanban":0}}`, 204)

	// 8. Shared device account switch on dev2: U02 signs in, ending U01's binding on dev2!
	tok2d21 := mintSSOToken(t, key, day21, "emp-02", "林青")
	checkDesktopResponse(t, f.request("POST", "/api/v1/org/binding", "", "", func(r *http.Request) {
		r.Header.Set("X-Project-ID", "desktop")
		r.Header.Set("X-Device-ID", dev2)
		r.Header.Set("Authorization", "Bearer "+tok2d21)
	}), 200)
	// U01 can no longer report org usage from dev2!
	sendOrgUsage(dev2, tok1d21, `{"batchId":"00000000000000000000000000000015","day":"2026-12-21","deploymentMode":"desktop_bundled","version":"0.6.2","desktopVersion":"0.6.2","os":"win32","osVersion":"10.0.26100","arch":"x64","supportedFeatures":["work-panel"],"features":{"work-panel":1}}`, 403)
	// Unbinding dev3 via DELETE /api/v1/org/binding stops future org usage.
	tok3d21 := mintSSOToken(t, key, day21, "emp-03", "顾远")
	checkDesktopResponse(t, f.request("DELETE", "/api/v1/org/binding", "", "", func(r *http.Request) {
		r.Header.Set("X-Project-ID", "desktop")
		r.Header.Set("X-Device-ID", dev3)
		r.Header.Set("Authorization", "Bearer "+tok3d21)
		r.Header.Del("Content-Type")
	}), 204)
	sendOrgUsage(dev3, tok3d21, `{"batchId":"00000000000000000000000000000016","day":"2026-12-21","deploymentMode":"desktop_bundled","version":"0.6.2","desktopVersion":"0.6.2","os":"win32","osVersion":"10.0.26100","arch":"x64","supportedFeatures":["work-panel"],"features":{"work-panel":1}}`, 403)

	// 9. Query heatmap matrix on 2026-12-24 (7 completed UTC days: 2026-12-17..2026-12-23).
	f.now = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	matRaw := checkDesktopResponse(t, f.request("GET", "/admin/org/usage/matrix?scope=all&days=7&os=win32&osVersion=10.0.26100&desktopVersion=0.6.2", "", "admin", func(r *http.Request) {
		r.Header.Del("X-Project-ID")
	}), 200)
	var mat org.MatrixResponse
	if err := json.Unmarshal([]byte(matRaw), &mat); err != nil {
		t.Fatal(err)
	}
	byDept := map[string]org.DepartmentUsageRow{}
	for _, r := range mat.Rows {
		byDept[r.DepartmentID] = r
	}
	findCell := func(row org.DepartmentUsageRow, feat string) org.FeatureCell {
		for _, c := range row.Cells {
			if c.Feature == feat {
				return c
			}
		}
		t.Fatalf("feature %s not found", feat)
		return org.FeatureCell{}
	}
	// D11 (pre-transfer): 8 uses, 1 user, 1 active day; kanban confirmed 0 (complete!); plugins missing!
	d11Row := byDept["D11"]
	wp11 := findCell(d11Row, "work-panel")
	kb11 := findCell(d11Row, "kanban")
	pl11 := findCell(d11Row, "plugins")
	if wp11.Uses != 8 || wp11.Users != 1 || wp11.ActiveDays != 1 || wp11.Partial {
		t.Fatalf("unexpected D11 work-panel cell: %+v", wp11)
	}
	if !kb11.HasData || kb11.Partial || kb11.Uses != 0 {
		t.Fatalf("expected confirmed complete zero for D11 kanban, got %+v", kb11)
	}
	if pl11.HasData || pl11.AdoptionRate != nil {
		t.Fatalf("expected missing (no data, nil rate) for unsupported plugins, got %+v", pl11)
	}
	// D12 (post-transfer): 6 uses from U01, partial because U02 never reported!
	wp12 := findCell(byDept["D12"], "work-panel")
	if wp12.Uses != 6 || wp12.Users != 1 || !wp12.Partial {
		t.Fatalf("unexpected D12 work-panel cell: %+v", wp12)
	}
	// Parent D10 deduplicates U01 across D11 + D12: 14 uses, 1 user, 2 active days!
	wp10 := findCell(byDept["D10"], "work-panel")
	if wp10.Uses != 14 || wp10.Users != 1 || wp10.ActiveDays != 2 {
		t.Fatalf("parent D10 failed deduplication: %+v", wp10)
	}
	// D20: 1 of 2 members reported -> partial=true, uses=4, coveredUsers=1, rosterUsers=2.
	wp20 := findCell(byDept["D20"], "work-panel")
	if !wp20.Partial || wp20.Uses != 4 || wp20.CoveredUsers != 1 || wp20.RosterUsers != 2 {
		t.Fatalf("unexpected D20 partial cell: %+v", wp20)
	}

	// Member drilldown + daily calendar drilldown.
	memRaw := checkDesktopResponse(t, f.request("GET", "/admin/org/usage/members?scope=all&days=7&departmentId=D11&includeSubtree=false", "", "admin", func(r *http.Request) {
		r.Header.Del("X-Project-ID")
	}), 200)
	var mem org.MembersUsageResponse
	_ = json.Unmarshal([]byte(memRaw), &mem)
	if len(mem.Rows) != 1 || mem.Rows[0].UserID != "U01" || mem.Rows[0].DeviceCount != 2 {
		t.Fatalf("unexpected D11 members: %+v", mem)
	}
	calRaw := checkDesktopResponse(t, f.request("GET", "/admin/org/usage/calendar?scope=all&days=7&departmentId=D11&includeSubtree=false&userId=U01&feature=work-panel&day=2026-12-18", "", "admin", func(r *http.Request) {
		r.Header.Del("X-Project-ID")
	}), 200)
	var cal org.CalendarResponse
	_ = json.Unmarshal([]byte(calRaw), &cal)
	if cal.Summary.Uses != 8 || len(cal.Calendar) != 7 || len(cal.DayDetail) != 1 || cal.DayDetail[0].Uses != 8 {
		t.Fatalf("unexpected calendar: %+v", cal)
	}

	// Verify current device for U01 now appears under D12 (post-transfer) and user detail preserves history!
	detailRaw := checkDesktopResponse(t, f.request("GET", "/admin/org/users/U01", "", "admin"), 200)
	var detail org.UserDetail
	_ = json.Unmarshal([]byte(detailRaw), &detail)
	if detail.DepartmentID != "D12" || len(detail.History) != 2 {
		t.Fatalf("expected U01 in D12 with 2 history entries, got %+v", detail)
	}

	// 10. Unmatched SSO subject submits org usage -> appears in __unknown__ attribution row!
	devUnk := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa9"
	tokUnk := mintSSOToken(t, key, f.now, "external-unknown", "External")
	checkDesktopResponse(t, f.request("POST", "/api/v1/org/binding", "", "", func(r *http.Request) {
		r.Header.Set("X-Project-ID", "desktop")
		r.Header.Set("X-Device-ID", devUnk)
		r.Header.Set("Authorization", "Bearer "+tokUnk)
	}), 200)
	sendOrgUsage(devUnk, tokUnk, `{"batchId":"00000000000000000000000000000019","day":"2026-12-22","deploymentMode":"desktop_bundled","version":"0.6.2","desktopVersion":"0.6.2","os":"win32","osVersion":"10.0.26100","arch":"x64","supportedFeatures":["work-panel"],"features":{"work-panel":2}}`, 204)
	unkMatRaw := checkDesktopResponse(t, f.request("GET", "/admin/org/usage/matrix?scope=all&days=7", "", "admin", func(r *http.Request) {
		r.Header.Del("X-Project-ID")
	}), 200)
	if !strings.Contains(unkMatRaw, `"departmentId":"__unknown__"`) {
		t.Fatalf("expected __unknown__ attribution row in matrix: %s", unkMatRaw)
	}

	// 11. Deactivating U01 closes active binding and blocks subsequent SSO binding & org usage!
	postImport("commit", "", "user_id,name,department_id,sso_subject,status\nU01,林青,D12,emp-01,inactive\n", 200)
	tok1Now := mintSSOToken(t, key, f.now, "emp-01", "林青")
	checkDesktopResponse(t, f.request("POST", "/api/v1/org/binding", "", "", func(r *http.Request) {
		r.Header.Set("X-Project-ID", "desktop")
		r.Header.Set("X-Device-ID", devEarly)
		r.Header.Set("Authorization", "Bearer "+tok1Now)
	}), 403)
	sendOrgUsage(devEarly, tok1Now, `{"batchId":"00000000000000000000000000000020","day":"2026-12-23","deploymentMode":"desktop_bundled","version":"0.6.2","desktopVersion":"0.6.2","os":"win32","osVersion":"10.0.26100","arch":"x64","supportedFeatures":["work-panel"],"features":{"work-panel":1}}`, 403)

	// 12. Admin manual unbind of dev2 records org.binding.revoked audit entry!
	var d2Detail org.UserDetail
	_ = json.Unmarshal([]byte(checkDesktopResponse(t, f.request("GET", "/admin/org/users/U02", "", "admin"), 200)), &d2Detail)
	if len(d2Detail.Bindings) != 1 || d2Detail.Bindings[0].UnboundAt != nil {
		t.Fatalf("expected 1 active binding for U02, got %+v", d2Detail.Bindings)
	}
	checkDesktopResponse(t, f.request("DELETE", "/admin/org/bindings/desktop/"+d2Detail.Bindings[0].InstallationID, "", "admin"), 204)
	audit2 := checkDesktopResponse(t, f.request("GET", "/admin/audit", "", "admin"), 200)
	if !strings.Contains(audit2, "org.binding.revoked") {
		t.Fatalf("expected org.binding.revoked in audit log: %s", audit2)
	}
}
