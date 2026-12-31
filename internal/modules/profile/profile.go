// Package profile validates and stores low-frequency, opt-in environment summaries.
package profile

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/linlay/error-hub-server/internal/platform"
)

const Tools = "powershell pwsh zsh bash fish python py pip uv poetry conda node npm pnpm yarn bun deno java maven gradle go rustc cargo dotnet homebrew winget choco scoop apt dnf git docker gh kubectl"

var (
	ValidID     = regexp.MustCompile("^[a-f0-9]{32}$")
	version     = regexp.MustCompile(`^[0-9]{1,6}\.[0-9]{1,6}\.[0-9]{1,6}(-(alpha|beta|rc|canary|internal)\.[0-9]{1,6})?$`)
	numeric     = regexp.MustCompile(`^[0-9]{1,8}(\.[0-9]{1,8}){0,3}$`)
	linux       = regexp.MustCompile(`^(ubuntu|debian|fedora|centos|rhel|alpine|rocky|arch|opensuse)-[0-9]{1,4}(\.[0-9]{1,4}){0,2}$`)
	ErrCapacity = errors.New("telemetry capacity reached")
)

func ValidMode(mode string) bool {
	return slices.Contains([]string{"desktop_bundled", "standalone_linux", "browser", "mobile"}, mode)
}

type Hardware map[string]any

var modelName = regexp.MustCompile(`^[\pL\pN ()+,._®™@-]{1,96}$`)
var deviceName = regexp.MustCompile(`^[^\pC\p{Zl}\p{Zp}/\\]{1,96}$`)

func (h *Hardware) UnmarshalJSON(data []byte) error {
	values := map[string]any{}
	if platform.ExactObject(data, "manufacturer model cpuModel cpuCores gpuModel memoryGB diskFreeBucket", &values) != nil {
		return platform.ErrInvalidJSON
	}
	for key, value := range values {
		text, _ := value.(string)
		n, _ := value.(float64)
		var valid bool
		switch key {
		case "cpuCores":
			valid = n >= 1 && n <= 1024 && n == float64(int(n))
		case "memoryGB":
			valid = n >= 1 && n <= 16384 && n == float64(int(n))
		case "diskFreeBucket":
			valid = slices.Contains([]string{"<10GB", "10-50GB", "50-100GB", "100-250GB", "250GB+"}, text)
		default:
			valid = modelName.MatchString(text) && strings.TrimSpace(text) == text
		}
		if !valid {
			return platform.ErrInvalidJSON
		}
	}
	*h = values
	return nil
}

type Snapshot struct {
	Hardware   Hardware          `json:"hardware,omitempty"`
	Mode       string            `json:"deploymentMode"`
	Version    string            `json:"version"`
	OS         string            `json:"os"`
	OSVersion  string            `json:"osVersion"`
	Arch       string            `json:"arch"`
	Toolchains map[string]string `json:"toolchains,omitempty"`
}
type Report struct {
	Snapshot
	DeviceName string            `json:"deviceName,omitempty"`
	Channel    string            `json:"channel"`
	Components map[string]string `json:"components,omitempty"`
}

func ValidVersion(value string) bool { return version.MatchString(value) }

func ValidOS(os string) bool {
	return slices.Contains([]string{"darwin", "win32", "linux", "android", "ios"}, os)
}

func ValidDeployment(mode, os string) bool {
	if !ValidOS(os) {
		return false
	}
	mobile := os == "android" || os == "ios"
	switch mode {
	case "standalone_linux":
		return os == "linux"
	case "desktop_bundled":
		return !mobile
	case "mobile":
		return mobile
	case "browser":
		return true
	default:
		return false
	}
}

func (s Snapshot) Valid() bool {
	return ValidDeployment(s.Mode, s.OS) && ValidVersion(s.Version) &&
		(slices.Contains([]string{"arm64", "x64", "amd64"}, s.Arch) || s.Mode == "mobile" && s.Arch == "unknown") &&
		(numeric.MatchString(s.OSVersion) || s.OS == "linux" && linux.MatchString(s.OSVersion)) &&
		(len(s.Toolchains) == 0 || s.Mode != "mobile" && s.Mode != "browser")
}

func ParseVersions(raw json.RawMessage, keys string, pattern *regexp.Regexp) (map[string]string, error) {
	values := map[string]string{}
	if len(raw) == 0 {
		return values, nil
	}
	if platform.ExactObject(raw, keys, &values) != nil {
		return nil, platform.ErrInvalidJSON
	}
	for _, v := range values {
		if !pattern.MatchString(v) {
			return nil, platform.ErrInvalidJSON
		}
	}
	return values, nil
}

func ParseTools(raw json.RawMessage) (map[string]string, error) {
	return ParseVersions(raw, Tools, numeric)
}

func Parse(raw []byte) (Report, error) {
	var wire struct {
		Mode                                  string `json:"deploymentMode"`
		Version, OS, OSVersion, Arch, Channel string
		DeviceName                            string
		Hardware                              Hardware
		Toolchains, Components                json.RawMessage
	}
	if platform.ExactObject(raw, "deploymentMode channel version components os osVersion arch toolchains hardware deviceName", &wire) != nil ||
		!slices.Contains([]string{"stable", "beta", "canary", "internal"}, wire.Channel) {
		return Report{}, platform.ErrInvalidJSON
	}
	if name := wire.DeviceName; name != "" && (wire.Mode != "desktop_bundled" || !deviceName.MatchString(name) || strings.TrimSpace(name) != name) {
		return Report{}, platform.ErrInvalidJSON
	}
	tools, err := ParseTools(wire.Toolchains)
	if err != nil {
		return Report{}, err
	}
	s := Snapshot{wire.Hardware, wire.Mode, wire.Version, wire.OS, wire.OSVersion, wire.Arch, tools}
	if !s.Valid() {
		return Report{}, platform.ErrInvalidJSON
	}
	components, err := ParseVersions(wire.Components, "desktop webclient platform mobile", version)
	return Report{Snapshot: s, DeviceName: wire.DeviceName, Channel: wire.Channel, Components: components}, err
}

const MaxDevices = 100000
const MaxDailyGroups = 1024

// Save accepts one regular snapshot and at most one changed snapshot per
// 24-hour window. Retries never refresh last_seen or inflate daily counts.
func Save(ctx context.Context, db *sql.DB, project, device string, r Report, now time.Time) error {
	digest := sha256.Sum256([]byte(project + "\x00" + device))
	refSum := sha256.Sum256([]byte(device))
	ref := hex.EncodeToString(refSum[:])
	components, _ := json.Marshal(r.Components)
	tools, _ := json.Marshal(r.Toolchains)
	hardware := []byte("{}")
	if len(r.Hardware) > 0 {
		hardware, _ = json.Marshal(r.Hardware)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var previous Report
	var oldHardware, oldTools, oldComponents string
	var last, start int64
	var refreshed bool
	err = tx.QueryRow(`SELECT deployment_mode,channel,version,os,os_version,arch,component_versions,toolchains,hardware,device_name,last_seen,window_start,refreshed
 FROM client_profile WHERE project_id=? AND device_hash=?`, project, digest[:]).Scan(&previous.Mode, &previous.Channel, &previous.Version, &previous.OS, &previous.OSVersion, &previous.Arch, &oldComponents, &oldTools, &oldHardware, &previous.DeviceName, &last, &start, &refreshed)
	now = now.UTC()
	stamp := now.UnixMilli()
	day := now.Format(time.DateOnly)
	exists := err == nil
	switch {
	case errors.Is(err, sql.ErrNoRows):
		var n int
		if err = tx.QueryRow("SELECT count(*) FROM client_profile").Scan(&n); err != nil {
			return err
		}
		if n >= MaxDevices {
			return ErrCapacity
		}
		start = stamp
	case err != nil:
		return err
	case stamp-start >= (24 * time.Hour).Milliseconds():
		start, refreshed = stamp, false
	default:
		if refreshed || stamp < last || (r.DeviceName == previous.DeviceName && r.Version == previous.Version && string(components) == oldComponents && string(tools) == oldTools && string(hardware) == oldHardware) {
			return nil
		}
		refreshed = true
	}
	_, err = tx.Exec(`INSERT INTO client_profile(project_id,device_hash,device_ref,device_name,deployment_mode,channel,version,os,os_version,arch,component_versions,toolchains,hardware,first_seen,last_seen,window_start,refreshed)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(project_id,device_hash) DO UPDATE SET
 device_ref=excluded.device_ref,device_name=excluded.device_name,deployment_mode=excluded.deployment_mode,channel=excluded.channel,version=excluded.version,os=excluded.os,os_version=excluded.os_version,
 arch=excluded.arch,component_versions=excluded.component_versions,toolchains=excluded.toolchains,hardware=excluded.hardware,
 last_seen=excluded.last_seen,window_start=excluded.window_start,refreshed=excluded.refreshed`,
		project, digest[:], ref, r.DeviceName, r.Mode, r.Channel, r.Version, r.OS, r.OSVersion, r.Arch, string(components), string(tools), string(hardware), stamp, stamp, start, refreshed)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT OR IGNORE INTO client_profile_version_seen(project_id,day,version,device_hash) VALUES(?,?,?,?)`,
		project, day, r.Version, digest[:]); err != nil {
		return err
	}
	if exists && time.UnixMilli(last).UTC().Format(time.DateOnly) == day {
		if previous.Mode == r.Mode && previous.Version == r.Version && previous.OS == r.OS {
			return tx.Commit()
		}
		args := []any{project, day, previous.Mode, previous.Version, previous.OS}
		const where = " WHERE project_id=? AND day=? AND deployment_mode=? AND version=? AND os=?"
		if _, err = tx.Exec("UPDATE client_profile_daily SET devices=devices-1"+where, args...); err != nil {
			return err
		}
		if _, err = tx.Exec("DELETE FROM client_profile_daily"+where+" AND devices=0", args...); err != nil {
			return err
		}
	}
	group := []any{project, day, r.Mode, r.Version, r.OS}
	updated, err := tx.Exec(`UPDATE client_profile_daily SET devices=devices+1
 WHERE project_id=? AND day=? AND deployment_mode=? AND version=? AND os=?`, group...)
	if err != nil {
		return err
	}
	if n, err := updated.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		// Bound cardinality even when every untrusted device reports a different version.
		var groups int
		if err = tx.QueryRow("SELECT count(*) FROM client_profile_daily WHERE project_id=? AND day=?", project, day).Scan(&groups); err != nil {
			return err
		}
		if groups >= MaxDailyGroups {
			return ErrCapacity
		}
		if _, err = tx.Exec("INSERT INTO client_profile_daily(project_id,day,deployment_mode,version,os,devices) VALUES(?,?,?,?,?,1)", group...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type DeviceMatch struct {
	InstallationID string
	OSVersion      string
	Hardware       Hardware

	DeviceName, UserID, UserName string
}

type Sample struct {
	DeviceRef  string
	OccurredAt int64
}

func Lookup(ctx context.Context, db *sql.DB, project string, samples []Sample, admin bool) (map[int]DeviceMatch, error) {
	if len(samples) == 0 {
		return nil, nil
	}
	args := make([]any, 0, 3*len(samples)+3)
	for i, sample := range samples {
		args = append(args, i, sample.DeviceRef, sample.OccurredAt)
	}
	// A rewritten directory row cannot establish who held the subject at binding time.
	rows, err := db.QueryContext(ctx, `WITH samples(idx,ref,at) AS (VALUES (?,?,?)`+strings.Repeat(",(?,?,?)", len(samples)-1)+`)
 SELECT s.idx,substr(lower(hex(p.device_hash)),1,12),p.os_version,p.hardware,iif(?,p.device_name,''),
 coalesce(u.id,''),coalesce(u.name,''),count(b.seq)
 FROM samples s JOIN client_profile p ON p.project_id=? AND p.device_ref=s.ref AND s.ref<>''
 LEFT JOIN installation_binding b ON ? AND b.project_id=p.project_id AND b.device_hash=p.device_hash
 AND b.source IN ('staffno','id_token') AND b.bound_at<=s.at AND (b.unbound_at IS NULL OR s.at<b.unbound_at)
 LEFT JOIN org_user u ON u.sso_issuer=b.sso_issuer AND u.sso_subject=b.sso_subject
 AND u.status='active' AND u.updated_at<=b.bound_at GROUP BY s.idx`, append(args, admin, project, admin)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]DeviceMatch{}
	for rows.Next() {
		var index, bindings int
		var hw string
		var s DeviceMatch
		if err = rows.Scan(&index, &s.InstallationID, &s.OSVersion, &hw, &s.DeviceName, &s.UserID, &s.UserName, &bindings); err != nil {
			return nil, err
		}
		if bindings != 1 {
			s.UserID, s.UserName = "", ""
		}
		_ = json.Unmarshal([]byte(hw), &s.Hardware)
		out[index] = s
	}
	return out, rows.Err()
}

type Bin struct {
	Key     string `json:"key"`
	Value   string `json:"value"`
	Devices int    `json:"devices"`
}
type Summary struct {
	Hardware      []Bin `json:"hardware"`
	Devices       int   `json:"devices"`
	Versions      []Bin `json:"versions"`
	Systems       []Bin `json:"systems"`
	Architectures []Bin `json:"architectures"`
	Modes         []Bin `json:"modes"`
	Channels      []Bin `json:"channels"`
	Components    []Bin `json:"components"`
}

func bins(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]Bin, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Bin{}
	for rows.Next() {
		var b Bin
		if err = rows.Scan(&b.Key, &b.Value, &b.Devices); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// Collapse long tails per day or per tool instead of truncating a result
// across all groups, which would undercount installations and detection rates.
func rankedVersions(ctx context.Context, tx *sql.Tx, grouped string, args ...any) ([]Bin, error) {
	return bins(ctx, tx, `WITH totals(k,v,n) AS (`+grouped+`), ranked AS (
 SELECT k,v,n,row_number() OVER (PARTITION BY k ORDER BY n DESC,v) rank FROM totals)
 SELECT k,CASE WHEN rank<=12 AND (k NOT IN ('model','cpuModel','gpuModel') OR n>1) THEN v ELSE 'other' END AS label,sum(n)
 FROM ranked GROUP BY k,label ORDER BY k DESC,min(rank)`, args...)
}

func Query(ctx context.Context, db *sql.DB, project, mode, view string, days int, now time.Time) (any, error) {
	if mode != "" && !ValidMode(mode) || (days != 7 && days != 30 && days != 90) {
		return nil, platform.ErrInvalidJSON
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	args := []any{project, now.UTC().AddDate(0, 0, -days).UnixMilli()}
	where := " WHERE project_id=? AND last_seen>?"
	if mode != "" {
		where += " AND deployment_mode=?"
		args = append(args, mode)
	}
	switch view {
	case "versions":
		args[1] = now.UTC().AddDate(0, 0, 1-days).Format(time.DateOnly)
		return rankedVersions(ctx, tx, "SELECT day,version,sum(devices) FROM client_profile_daily"+strings.Replace(where, "last_seen>?", "day>=?", 1)+" GROUP BY day,version", args...)
	case "toolchains":
		return rankedVersions(ctx, tx, "SELECT j.key,j.value,count(*) FROM client_profile,json_each(toolchains) j"+where+" GROUP BY j.key,j.value", args...)
	}
	var s Summary
	if err = tx.QueryRow("SELECT count(*) FROM client_profile"+where, args...).Scan(&s.Devices); err != nil {
		return nil, err
	}
	for projection, target := range map[string]*[]Bin{
		"'',version": &s.Versions, "os,os_version": &s.Systems, "'',arch": &s.Architectures,
		"'',deployment_mode": &s.Modes, "'',channel": &s.Channels,
	} {
		*target, err = bins(ctx, tx, "SELECT "+projection+",count(*) FROM client_profile"+where+" GROUP BY 1,2 ORDER BY 3 DESC,1,2 LIMIT 50", args...)
		if err != nil {
			return nil, err
		}
	}
	s.Hardware, err = rankedVersions(ctx, tx, "SELECT j.key,CAST(j.value AS TEXT),count(*) FROM client_profile,json_each(hardware) j"+where+" GROUP BY j.key,j.value", args...)
	if err != nil {
		return nil, err
	}
	s.Components, err = bins(ctx, tx, "SELECT j.key,j.value,count(*) FROM client_profile,json_each(component_versions) j"+where+" GROUP BY j.key,j.value ORDER BY 3 DESC,1,2 LIMIT 50", args...)
	return s, err
}
