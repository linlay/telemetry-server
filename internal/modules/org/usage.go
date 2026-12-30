package org

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/linlay/error-hub-server/internal/modules/profile"
	"github.com/linlay/error-hub-server/internal/platform"
)

const (
	MaxOrgUsageCount    = 1_000_000
	MaxOrgUsageFeatures = 32
	UnknownDeptID       = "__unknown__"
)

var (
	ErrBindingRequired = errors.New("active installation binding required")
	DefaultFeatures    = []string{
		"work-panel", "kanban", "browser-use", "plugins",
		"tunnel", "agent-platform", "conversation-share",
	}
	allowedFeatures = strings.Fields(platform.Modules)
)

func ValidFeature(name string) bool {
	return name != "" && name != "unknown" && slices.Contains(allowedFeatures, name)
}

type OrgUsageReport struct {
	BatchID           string
	Day               string
	Mode              string
	Version           string
	DesktopVersion    string
	OS                string
	OSVersion         string
	Arch              string
	SupportedFeatures []string
	Counts            map[string]int
}

func ParseOrgUsage(raw []byte, fixedDesktop bool, now time.Time) (OrgUsageReport, error) {
	var w struct {
		BatchID           string          `json:"batchId"`
		Day               string          `json:"day"`
		DeploymentMode    string          `json:"deploymentMode"`
		Version           string          `json:"version"`
		DesktopVersion    string          `json:"desktopVersion"`
		OS                string          `json:"os"`
		OSVersion         string          `json:"osVersion"`
		Arch              string          `json:"arch"`
		SupportedFeatures []string        `json:"supportedFeatures"`
		Features          json.RawMessage `json:"features"`
	}
	if platform.ExactObject(raw, "batchId day deploymentMode version desktopVersion os osVersion arch supportedFeatures features", &w) != nil {
		return OrgUsageReport{}, platform.ErrInvalidJSON
	}
	if !profile.ValidID.MatchString(w.BatchID) {
		return OrgUsageReport{}, platform.ErrInvalidJSON
	}
	day, err := time.Parse(time.DateOnly, w.Day)
	today := now.UTC().Truncate(24 * time.Hour)
	if err != nil || day.After(today) || day.Before(today.AddDate(0, 0, -30)) {
		return OrgUsageReport{}, platform.ErrInvalidJSON
	}
	snap := profile.Snapshot{
		Mode:      w.DeploymentMode,
		Version:   w.Version,
		OS:        w.OS,
		OSVersion: w.OSVersion,
		Arch:      w.Arch,
	}
	if !snap.Valid() {
		return OrgUsageReport{}, platform.ErrInvalidJSON
	}
	desktopVer := w.DesktopVersion
	if desktopVer != "" {
		if !profile.ValidVersion(desktopVer) {
			return OrgUsageReport{}, platform.ErrInvalidJSON
		}
	} else if fixedDesktop {
		desktopVer = w.Version
	}
	if len(w.SupportedFeatures) == 0 || len(w.SupportedFeatures) > MaxOrgUsageFeatures {
		return OrgUsageReport{}, platform.ErrInvalidJSON
	}
	supportedSet := map[string]struct{}{}
	supported := make([]string, 0, len(w.SupportedFeatures))
	for _, f := range w.SupportedFeatures {
		if !ValidFeature(f) {
			return OrgUsageReport{}, platform.ErrInvalidJSON
		}
		if _, dup := supportedSet[f]; dup {
			return OrgUsageReport{}, platform.ErrInvalidJSON
		}
		supportedSet[f] = struct{}{}
		supported = append(supported, f)
	}
	counts := make(map[string]int, len(supported))
	for _, f := range supported {
		counts[f] = 0
	}
	if len(w.Features) > 0 {
		var parsed map[string]int
		if err = platform.ExactObject(w.Features, strings.Join(supported, " "), &parsed); err != nil {
			return OrgUsageReport{}, platform.ErrInvalidJSON
		}
		for f, n := range parsed {
			if n < 0 || n > MaxOrgUsageCount {
				return OrgUsageReport{}, platform.ErrInvalidJSON
			}
			counts[f] = n
		}
	}
	return OrgUsageReport{
		BatchID:           w.BatchID,
		Day:               w.Day,
		Mode:              w.DeploymentMode,
		Version:           w.Version,
		DesktopVersion:    desktopVer,
		OS:                w.OS,
		OSVersion:         w.OSVersion,
		Arch:              w.Arch,
		SupportedFeatures: supported,
		Counts:            counts,
	}, nil
}

// SaveOrgUsage deduplicates by (project, batchId), verifies an active SSO binding,
// resolves the department effective on report.Day, and persists explicit feature counts
// without touching anonymous usage_daily.
func SaveOrgUsage(ctx context.Context, db *sql.DB, project, deviceID, issuer, subject string, r OrgUsageReport, now time.Time) error {
	if !validClaim(issuer) || !validClaim(subject) {
		return platform.ErrInvalidJSON
	}
	digest := DeviceDigest(project, deviceID)
	stamp := now.UTC().UnixMilli()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Verify active binding for this exact SSO identity on this installation.
	var bindingSeq int64
	err = tx.QueryRowContext(ctx, `SELECT seq FROM installation_binding
 WHERE project_id=? AND device_hash=? AND sso_issuer=? AND sso_subject=? AND source='sso' AND unbound_at IS NULL`,
		project, digest, issuer, subject).Scan(&bindingSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrBindingRequired
	}
	if err != nil {
		return err
	}

	// Resolve user and point-in-time department for r.Day.
	var userID, curDept, curStatus string
	err = tx.QueryRowContext(ctx, `SELECT id,department_id,status FROM org_user WHERE sso_issuer=? AND sso_subject=?`,
		issuer, subject).Scan(&userID, &curDept, &curStatus)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	deptID := ""
	if err == nil {
		if curStatus == "inactive" {
			return ErrUserInactive
		}
		dayTime, _ := time.Parse(time.DateOnly, r.Day)
		dayEndMs := dayTime.AddDate(0, 0, 1).UnixMilli()
		var histDept, histStatus string
		hErr := tx.QueryRowContext(ctx, `SELECT department_id,status FROM org_user_history
 WHERE user_id=? AND effective_from < ? ORDER BY effective_from DESC, seq DESC LIMIT 1`, userID, dayEndMs).
			Scan(&histDept, &histStatus)
		switch {
		case hErr == nil:
			if histStatus == "inactive" {
				return ErrUserInactive
			}
			deptID = histDept
		case errors.Is(hErr, sql.ErrNoRows):
			// Report day precedes initial roster import; use earliest known membership.
			var firstDept string
			if fErr := tx.QueryRowContext(ctx, `SELECT department_id FROM org_user_history WHERE user_id=? ORDER BY seq ASC LIMIT 1`, userID).Scan(&firstDept); fErr == nil {
				deptID = firstDept
			} else {
				deptID = curDept
			}
		default:
			return hErr
		}
	}

	// Idempotent batch deduplication.
	res, err := tx.ExecContext(ctx, `INSERT INTO org_usage_batch(project_id,batch_id,day,received_at) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`,
		project, r.BatchID, r.Day, stamp)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}

	if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO org_usage_report(
 project_id,day,user_id,department_id,sso_issuer,sso_subject,device_hash,deployment_mode,version,desktop_version,os,os_version,arch)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		project, r.Day, userID, deptID, issuer, subject, digest, r.Mode, r.Version, r.DesktopVersion, r.OS, r.OSVersion, r.Arch); err != nil {
		return err
	}

	for _, feat := range r.SupportedFeatures {
		if _, err = tx.ExecContext(ctx, `INSERT INTO org_usage_daily(
 project_id,day,user_id,department_id,sso_issuer,sso_subject,device_hash,deployment_mode,version,desktop_version,os,os_version,arch,feature,uses)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT DO UPDATE SET uses=uses+excluded.uses`,
			project, r.Day, userID, deptID, issuer, subject, digest, r.Mode, r.Version, r.DesktopVersion, r.OS, r.OSVersion, r.Arch, feat, r.Counts[feat]); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type UsageQuery struct {
	ProjectID      string
	DepartmentID   string
	IncludeSubtree bool
	UserID         string
	Search         string
	Feature        string
	Day            string
	OS             string
	OSVersion      string
	Version        string
	DesktopVersion string
	Arch           string
	Days           int
}

func ParseUsageQuery(q url.Values, projectID string) (UsageQuery, error) {
	uq := UsageQuery{
		ProjectID:      projectID,
		IncludeSubtree: true,
		Days:           30,
	}
	for key, values := range q {
		if len(values) != 1 || values[0] == "" {
			return UsageQuery{}, platform.ErrInvalidJSON
		}
		v := values[0]
		switch key {
		case "scope":
			if v != "all" {
				return UsageQuery{}, platform.ErrInvalidJSON
			}
		case "days":
			n, err := strconv.Atoi(v)
			if err != nil || (n != 7 && n != 30 && n != 90) {
				return UsageQuery{}, platform.ErrInvalidJSON
			}
			uq.Days = n
		case "departmentId":
			if v != UnknownDeptID && !IDPattern.MatchString(v) {
				return UsageQuery{}, platform.ErrInvalidJSON
			}
			uq.DepartmentID = v
		case "includeSubtree":
			if v != "true" && v != "false" {
				return UsageQuery{}, platform.ErrInvalidJSON
			}
			uq.IncludeSubtree = v == "true"
		case "userId":
			if !IDPattern.MatchString(v) {
				return UsageQuery{}, platform.ErrInvalidJSON
			}
			uq.UserID = v
		case "q":
			if len(v) > 64 || strings.ContainsRune(v, 0) {
				return UsageQuery{}, platform.ErrInvalidJSON
			}
			uq.Search = strings.TrimSpace(v)
			if uq.Search == "" {
				return UsageQuery{}, platform.ErrInvalidJSON
			}
		case "feature":
			if !ValidFeature(v) {
				return UsageQuery{}, platform.ErrInvalidJSON
			}
			uq.Feature = v
		case "day":
			if _, err := time.Parse(time.DateOnly, v); err != nil {
				return UsageQuery{}, platform.ErrInvalidJSON
			}
			uq.Day = v
		case "os":
			if !profile.ValidOS(v) {
				return UsageQuery{}, platform.ErrInvalidJSON
			}
			uq.OS = v
		case "osVersion":
			if !osVersionPrefix.MatchString(v) {
				return UsageQuery{}, platform.ErrInvalidJSON
			}
			uq.OSVersion = v
		case "version":
			if !profile.ValidVersion(v) {
				return UsageQuery{}, platform.ErrInvalidJSON
			}
			uq.Version = v
		case "desktopVersion":
			if !profile.ValidVersion(v) {
				return UsageQuery{}, platform.ErrInvalidJSON
			}
			uq.DesktopVersion = v
		case "arch":
			if !slices.Contains([]string{"arm64", "x64", "amd64", "unknown"}, v) {
				return UsageQuery{}, platform.ErrInvalidJSON
			}
			uq.Arch = v
		default:
			return UsageQuery{}, platform.ErrInvalidJSON
		}
	}
	return uq, nil
}

type FeatureCell struct {
	Feature      string   `json:"feature"`
	Uses         int64    `json:"uses"`
	Users        int      `json:"users"`
	ActiveDays   int      `json:"activeDays"`
	CoveredUsers int      `json:"coveredUsers"`
	RosterUsers  int      `json:"rosterUsers"`
	Partial      bool     `json:"partial"`
	HasData      bool     `json:"hasData"`
	AdoptionRate *float64 `json:"adoptionRate"`
}

type DepartmentUsageRow struct {
	DepartmentID   string        `json:"departmentId"`
	ParentID       string        `json:"parentId"`
	DepartmentName string        `json:"departmentName"`
	Unknown        bool          `json:"unknown,omitempty"`
	RosterUsers    int           `json:"rosterUsers"`
	ReportedUsers  int           `json:"reportedUsers"`
	Cells          []FeatureCell `json:"cells"`
}

type UsageFacets struct {
	OSVersions      []profile.Bin `json:"osVersions"`
	DesktopVersions []string      `json:"desktopVersions"`
}

type MatrixResponse struct {
	From     string               `json:"from"`
	To       string               `json:"to"`
	Days     int                  `json:"days"`
	Features []string             `json:"features"`
	Rows     []DepartmentUsageRow `json:"rows"`
	Facets   UsageFacets          `json:"facets"`
}

type MemberFeatureCell struct {
	Feature    string `json:"feature"`
	Uses       int64  `json:"uses"`
	ActiveDays int    `json:"activeDays"`
	Covered    bool   `json:"covered"`
	Partial    bool   `json:"partial"`
}

type MemberUsageRow struct {
	UserID         string              `json:"userId"`
	UserName       string              `json:"userName"`
	DepartmentID   string              `json:"departmentId"`
	DepartmentName string              `json:"departmentName"`
	Status         string              `json:"status"`
	Reported       bool                `json:"reported"`
	DeviceCount    int                 `json:"deviceCount"`
	Cells          []MemberFeatureCell `json:"cells"`
}

type MembersUsageResponse struct {
	From           string           `json:"from"`
	To             string           `json:"to"`
	Days           int              `json:"days"`
	DepartmentID   string           `json:"departmentId"`
	DepartmentName string           `json:"departmentName"`
	Features       []string         `json:"features"`
	Rows           []MemberUsageRow `json:"rows"`
}

type CalendarDay struct {
	Day          string `json:"day"`
	Uses         int64  `json:"uses"`
	Users        int    `json:"users"`
	CoveredUsers int    `json:"coveredUsers"`
	RosterUsers  int    `json:"rosterUsers"`
	Partial      bool   `json:"partial"`
	HasData      bool   `json:"hasData"`
}

type CalendarDayMember struct {
	UserID         string `json:"userId"`
	UserName       string `json:"userName"`
	DepartmentName string `json:"departmentName"`
	Uses           int64  `json:"uses"`
	State          string `json:"state"` // "used", "zero", "partial", "unknown"
}

type CalendarResponse struct {
	From           string              `json:"from"`
	To             string              `json:"to"`
	Days           int                 `json:"days"`
	Feature        string              `json:"feature"`
	DepartmentID   string              `json:"departmentId,omitempty"`
	DepartmentName string              `json:"departmentName,omitempty"`
	UserID         string              `json:"userId,omitempty"`
	UserName       string              `json:"userName,omitempty"`
	Summary        FeatureCell         `json:"summary"`
	Calendar       []CalendarDay       `json:"calendar"`
	DayDetail      []CalendarDayMember `json:"dayDetail,omitempty"`
	SelectedDay    string              `json:"selectedDay,omitempty"`
}

type usageSnapshot struct {
	fromDay, toDay string
	fromMs, toMs   int64
	depts          map[string]deptMeta
	deptOrder      []string
	children       map[string][]string
	users          map[string]userMeta
	// dept -> set of roster user IDs belonging to that exact dept during [fromMs, toMs)
	deptRoster map[string]map[string]struct{}
	// report records filtered by project + env + search
	reports []reportRow
	// daily feature usage records filtered by project + env + search
	daily []dailyRow
	// facets from org_usage_report within project + period
	facets UsageFacets
}

type deptMeta struct {
	id, parentID, name string
}

type userMeta struct {
	id, name, deptID, ssoSubject, status string
}

type reportKey struct {
	projectID, day, userID, deptID, issuer, subject, deviceHex, mode, ver, desktopVer, os, osVer, arch string
}

type reportRow struct {
	key reportKey
}

type dailyRow struct {
	key     reportKey
	feature string
	uses    int64
}

func (s *usageSnapshot) subtreeDepts(root string, includeSubtree bool) map[string]struct{} {
	set := map[string]struct{}{root: {}}
	if !includeSubtree {
		return set
	}
	queue := []string{root}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, ch := range s.children[cur] {
			if _, seen := set[ch]; !seen {
				set[ch] = struct{}{}
				queue = append(queue, ch)
			}
		}
	}
	return set
}

func matchesSearch(search string, u userMeta, deptName string) bool {
	if search == "" {
		return true
	}
	needle := strings.ToLower(search)
	return strings.Contains(strings.ToLower(u.id), needle) ||
		strings.Contains(strings.ToLower(u.name), needle) ||
		strings.Contains(strings.ToLower(u.ssoSubject), needle) ||
		strings.Contains(strings.ToLower(deptName), needle)
}

func loadUsageSnapshot(ctx context.Context, db *sql.DB, uq UsageQuery, now time.Time) (*usageSnapshot, error) {
	today := now.UTC().Truncate(24 * time.Hour)
	fromTime := today.AddDate(0, 0, -uq.Days)
	toTime := today.AddDate(0, 0, -1)
	fromDay := fromTime.Format(time.DateOnly)
	toDay := toTime.Format(time.DateOnly)
	fromMs := fromTime.UnixMilli()
	toMs := today.UnixMilli()

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	snap := &usageSnapshot{
		fromDay:    fromDay,
		toDay:      toDay,
		fromMs:     fromMs,
		toMs:       toMs,
		depts:      map[string]deptMeta{},
		children:   map[string][]string{},
		users:      map[string]userMeta{},
		deptRoster: map[string]map[string]struct{}{},
		facets: UsageFacets{
			OSVersions:      []profile.Bin{},
			DesktopVersions: []string{},
		},
	}

	dRows, err := tx.QueryContext(ctx, "SELECT id,parent_id,name FROM org_department ORDER BY parent_id,id")
	if err != nil {
		return nil, err
	}
	for dRows.Next() {
		var d deptMeta
		if err = dRows.Scan(&d.id, &d.parentID, &d.name); err != nil {
			dRows.Close()
			return nil, err
		}
		snap.depts[d.id] = d
		snap.deptOrder = append(snap.deptOrder, d.id)
		if d.parentID != "" {
			snap.children[d.parentID] = append(snap.children[d.parentID], d.id)
		}
	}
	if err = dRows.Err(); err != nil {
		dRows.Close()
		return nil, err
	}
	dRows.Close()

	uRows, err := tx.QueryContext(ctx, "SELECT id,name,department_id,sso_subject,status FROM org_user ORDER BY id")
	if err != nil {
		return nil, err
	}
	for uRows.Next() {
		var u userMeta
		if err = uRows.Scan(&u.id, &u.name, &u.deptID, &u.ssoSubject, &u.status); err != nil {
			uRows.Close()
			return nil, err
		}
		snap.users[u.id] = u
	}
	if err = uRows.Err(); err != nil {
		uRows.Close()
		return nil, err
	}
	uRows.Close()

	addRoster := func(deptID, userID string) {
		u, ok := snap.users[userID]
		if !ok {
			return
		}
		if uq.UserID != "" && u.id != uq.UserID {
			return
		}
		deptName := snap.depts[deptID].name
		if !matchesSearch(uq.Search, u, deptName) {
			return
		}
		if snap.deptRoster[deptID] == nil {
			snap.deptRoster[deptID] = map[string]struct{}{}
		}
		snap.deptRoster[deptID][userID] = struct{}{}
	}

	// Attribute roster membership accurately using effective-dated history:
	// users with history overlapping [fromMs, toMs) count in those exact departments;
	// users whose initial import happened after toMs fall back to their earliest active department.
	seenHistory := map[string]bool{}
	hRows, err := tx.QueryContext(ctx, `SELECT user_id,department_id,status FROM org_user_history
 WHERE effective_from < ? AND (effective_to IS NULL OR effective_to > ?)`, toMs, fromMs)
	if err != nil {
		return nil, err
	}
	for hRows.Next() {
		var uid, did, status string
		if err = hRows.Scan(&uid, &did, &status); err != nil {
			hRows.Close()
			return nil, err
		}
		seenHistory[uid] = true
		if status == "active" {
			addRoster(did, uid)
		}
	}
	if err = hRows.Err(); err != nil {
		hRows.Close()
		return nil, err
	}
	hRows.Close()

	// Users created after toMs (e.g. roster imported today while viewing completed UTC days).
	for _, u := range snap.users {
		if seenHistory[u.id] || u.status != "active" {
			continue
		}
		var hasEarlier bool
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM org_user_history WHERE user_id=? AND effective_from < ?)", u.id, toMs).Scan(&hasEarlier); err != nil {
			return nil, err
		}
		if !hasEarlier {
			var firstDept string
			if fErr := tx.QueryRowContext(ctx, "SELECT department_id FROM org_user_history WHERE user_id=? ORDER BY seq ASC LIMIT 1", u.id).Scan(&firstDept); fErr == nil {
				addRoster(firstDept, u.id)
			} else {
				addRoster(u.deptID, u.id)
			}
		}
	}

	// Facets over the period + project scope.
	facetWhere := " WHERE day BETWEEN ? AND ?"
	facetArgs := []any{fromDay, toDay}
	if uq.ProjectID != "" {
		facetWhere += " AND project_id=?"
		facetArgs = append(facetArgs, uq.ProjectID)
	}
	if fRows, qErr := tx.QueryContext(ctx, "SELECT os,os_version,count(*) FROM org_usage_report"+facetWhere+" GROUP BY os,os_version ORDER BY 3 DESC,1,2 DESC LIMIT 100", facetArgs...); qErr != nil {
		return nil, qErr
	} else {
		for fRows.Next() {
			var b profile.Bin
			if err = fRows.Scan(&b.Key, &b.Value, &b.Devices); err != nil {
				fRows.Close()
				return nil, err
			}
			snap.facets.OSVersions = append(snap.facets.OSVersions, b)
		}
		fRows.Close()
	}
	if fRows, qErr := tx.QueryContext(ctx, "SELECT desktop_version FROM org_usage_report"+facetWhere+" AND desktop_version<>'' GROUP BY desktop_version ORDER BY count(*) DESC, desktop_version DESC LIMIT 100", facetArgs...); qErr != nil {
		return nil, qErr
	} else {
		for fRows.Next() {
			var v string
			if err = fRows.Scan(&v); err != nil {
				fRows.Close()
				return nil, err
			}
			snap.facets.DesktopVersions = append(snap.facets.DesktopVersions, v)
		}
		fRows.Close()
	}

	envWhere := " WHERE day BETWEEN ? AND ?"
	envArgs := []any{fromDay, toDay}
	if uq.ProjectID != "" {
		envWhere += " AND project_id=?"
		envArgs = append(envArgs, uq.ProjectID)
	}
	if uq.UserID != "" {
		envWhere += " AND user_id=?"
		envArgs = append(envArgs, uq.UserID)
	}
	if uq.OS != "" {
		envWhere += " AND os=?"
		envArgs = append(envArgs, uq.OS)
	}
	if uq.OSVersion != "" {
		envWhere += " AND substr(os_version,1,length(?))=?"
		envArgs = append(envArgs, uq.OSVersion, uq.OSVersion)
	}
	if uq.Version != "" {
		envWhere += " AND version=?"
		envArgs = append(envArgs, uq.Version)
	}
	if uq.DesktopVersion != "" {
		envWhere += " AND desktop_version=?"
		envArgs = append(envArgs, uq.DesktopVersion)
	}
	if uq.Arch != "" {
		envWhere += " AND arch=?"
		envArgs = append(envArgs, uq.Arch)
	}

	matchesReportSearch := func(k reportKey) bool {
		if uq.Search == "" {
			return true
		}
		if k.userID != "" {
			if u, ok := snap.users[k.userID]; ok {
				return matchesSearch(uq.Search, u, snap.depts[k.deptID].name)
			}
		}
		return strings.Contains(strings.ToLower(k.subject), strings.ToLower(uq.Search))
	}

	rRows, err := tx.QueryContext(ctx, `SELECT project_id,day,user_id,department_id,sso_issuer,sso_subject,lower(hex(device_hash)),deployment_mode,version,desktop_version,os,os_version,arch
 FROM org_usage_report`+envWhere, envArgs...)
	if err != nil {
		return nil, err
	}
	for rRows.Next() {
		var k reportKey
		if err = rRows.Scan(&k.projectID, &k.day, &k.userID, &k.deptID, &k.issuer, &k.subject, &k.deviceHex, &k.mode, &k.ver, &k.desktopVer, &k.os, &k.osVer, &k.arch); err != nil {
			rRows.Close()
			return nil, err
		}
		if matchesReportSearch(k) {
			snap.reports = append(snap.reports, reportRow{key: k})
		}
	}
	if err = rRows.Err(); err != nil {
		rRows.Close()
		return nil, err
	}
	rRows.Close()

	dailyWhere := envWhere
	dailyArgs := append([]any(nil), envArgs...)
	if uq.Feature != "" {
		dailyWhere += " AND feature=?"
		dailyArgs = append(dailyArgs, uq.Feature)
	}
	fRows, err := tx.QueryContext(ctx, `SELECT project_id,day,user_id,department_id,sso_issuer,sso_subject,lower(hex(device_hash)),deployment_mode,version,desktop_version,os,os_version,arch,feature,uses
 FROM org_usage_daily`+dailyWhere, dailyArgs...)
	if err != nil {
		return nil, err
	}
	for fRows.Next() {
		var row dailyRow
		if err = fRows.Scan(&row.key.projectID, &row.key.day, &row.key.userID, &row.key.deptID, &row.key.issuer, &row.key.subject, &row.key.deviceHex,
			&row.key.mode, &row.key.ver, &row.key.desktopVer, &row.key.os, &row.key.osVer, &row.key.arch, &row.feature, &row.uses); err != nil {
			fRows.Close()
			return nil, err
		}
		if matchesReportSearch(row.key) {
			snap.daily = append(snap.daily, row)
		}
	}
	if err = fRows.Err(); err != nil {
		fRows.Close()
		return nil, err
	}
	fRows.Close()
	return snap, nil
}

func actorKey(k reportKey) string {
	if k.userID != "" {
		return "u:" + k.userID
	}
	return "s:" + k.issuer + "\x00" + k.subject
}

func featureListFor(uq UsageQuery, snap *usageSnapshot) []string {
	if uq.Feature != "" {
		return []string{uq.Feature}
	}
	out := append([]string(nil), DefaultFeatures...)
	seen := map[string]bool{}
	for _, f := range out {
		seen[f] = true
	}
	var extras []string
	for _, d := range snap.daily {
		if !seen[d.feature] {
			seen[d.feature] = true
			extras = append(extras, d.feature)
		}
	}
	sort.Strings(extras)
	return append(out, extras...)
}

func computeCell(feature string, rosterCount int, reports []reportRow, daily []dailyRow) FeatureCell {
	cell := FeatureCell{
		Feature:     feature,
		RosterUsers: rosterCount,
	}
	supportedReports := map[reportKey]bool{}
	coveredUsers := map[string]struct{}{}
	activeUsers := map[string]struct{}{}
	activeDays := map[string]struct{}{}

	for _, d := range daily {
		if d.feature != feature {
			continue
		}
		supportedReports[d.key] = true
		ak := actorKey(d.key)
		coveredUsers[ak] = struct{}{}
		cell.Uses += d.uses
		if d.uses > 0 {
			activeUsers[ak] = struct{}{}
			activeDays[d.key.day] = struct{}{}
		}
	}

	hasUnsupported := false
	for _, r := range reports {
		if !supportedReports[r.key] {
			hasUnsupported = true
			break
		}
	}

	cell.Users = len(activeUsers)
	cell.ActiveDays = len(activeDays)
	cell.CoveredUsers = len(coveredUsers)
	cell.HasData = cell.CoveredUsers > 0
	if cell.HasData {
		if rosterCount > 0 && cell.CoveredUsers < rosterCount {
			cell.Partial = true
		}
		if hasUnsupported {
			cell.Partial = true
		}
		rate := float64(cell.Users) / float64(cell.CoveredUsers)
		cell.AdoptionRate = &rate
	}
	return cell
}

func QueryUsageMatrix(ctx context.Context, db *sql.DB, uq UsageQuery, now time.Time) (MatrixResponse, error) {
	snap, err := loadUsageSnapshot(ctx, db, uq, now)
	if err != nil {
		return MatrixResponse{}, err
	}
	features := featureListFor(uq, snap)
	resp := MatrixResponse{
		From:     snap.fromDay,
		To:       snap.toDay,
		Days:     uq.Days,
		Features: features,
		Rows:     []DepartmentUsageRow{},
		Facets:   snap.facets,
	}

	var deptIDs []string
	if uq.DepartmentID == UnknownDeptID {
		deptIDs = nil
	} else if uq.DepartmentID != "" {
		if _, ok := snap.depts[uq.DepartmentID]; ok {
			if uq.IncludeSubtree {
				sub := snap.subtreeDepts(uq.DepartmentID, true)
				for _, id := range snap.deptOrder {
					if _, ok := sub[id]; ok {
						deptIDs = append(deptIDs, id)
					}
				}
			} else {
				deptIDs = []string{uq.DepartmentID}
			}
		}
	} else {
		deptIDs = snap.deptOrder
	}

	for _, id := range deptIDs {
		d := snap.depts[id]
		scopeSet := snap.subtreeDepts(id, uq.IncludeSubtree)
		rosterSet := map[string]struct{}{}
		for sid := range scopeSet {
			for uid := range snap.deptRoster[sid] {
				rosterSet[uid] = struct{}{}
			}
		}
		var subReports []reportRow
		reportedSet := map[string]struct{}{}
		for _, r := range snap.reports {
			if _, ok := scopeSet[r.key.deptID]; ok {
				subReports = append(subReports, r)
				reportedSet[actorKey(r.key)] = struct{}{}
			}
		}
		if len(rosterSet) == 0 && len(subReports) == 0 {
			continue
		}
		var subDaily []dailyRow
		for _, dl := range snap.daily {
			if _, ok := scopeSet[dl.key.deptID]; ok {
				subDaily = append(subDaily, dl)
			}
		}
		row := DepartmentUsageRow{
			DepartmentID:   d.id,
			ParentID:       d.parentID,
			DepartmentName: d.name,
			RosterUsers:    len(rosterSet),
			ReportedUsers:  len(reportedSet),
			Cells:          make([]FeatureCell, 0, len(features)),
		}
		for _, f := range features {
			row.Cells = append(row.Cells, computeCell(f, len(rosterSet), subReports, subDaily))
		}
		resp.Rows = append(resp.Rows, row)
	}

	// Unknown department attribution gets its own row when present.
	if uq.DepartmentID == "" || uq.DepartmentID == UnknownDeptID {
		var unkReports []reportRow
		unkActors := map[string]struct{}{}
		for _, r := range snap.reports {
			if r.key.deptID == "" {
				unkReports = append(unkReports, r)
				unkActors[actorKey(r.key)] = struct{}{}
			}
		}
		if len(unkReports) > 0 {
			var unkDaily []dailyRow
			for _, dl := range snap.daily {
				if dl.key.deptID == "" {
					unkDaily = append(unkDaily, dl)
				}
			}
			row := DepartmentUsageRow{
				DepartmentID:   UnknownDeptID,
				DepartmentName: "Unknown attribution",
				Unknown:        true,
				RosterUsers:    0,
				ReportedUsers:  len(unkActors),
				Cells:          make([]FeatureCell, 0, len(features)),
			}
			for _, f := range features {
				cell := computeCell(f, len(unkActors), unkReports, unkDaily)
				cell.RosterUsers = 0
				cell.Partial = cell.HasData
				row.Cells = append(row.Cells, cell)
			}
			resp.Rows = append(resp.Rows, row)
		}
	}
	return resp, nil
}

func QueryUsageMembers(ctx context.Context, db *sql.DB, uq UsageQuery, now time.Time) (MembersUsageResponse, error) {
	snap, err := loadUsageSnapshot(ctx, db, uq, now)
	if err != nil {
		return MembersUsageResponse{}, err
	}
	features := featureListFor(uq, snap)
	resp := MembersUsageResponse{
		From:         snap.fromDay,
		To:           snap.toDay,
		Days:         uq.Days,
		DepartmentID: uq.DepartmentID,
		Features:     features,
		Rows:         []MemberUsageRow{},
	}

	var scopeSet map[string]struct{}
	if uq.DepartmentID == UnknownDeptID {
		resp.DepartmentName = "Unknown attribution"
		scopeSet = map[string]struct{}{"": {}}
	} else if uq.DepartmentID != "" {
		if d, ok := snap.depts[uq.DepartmentID]; ok {
			resp.DepartmentName = d.name
		}
		scopeSet = snap.subtreeDepts(uq.DepartmentID, uq.IncludeSubtree)
	}

	inScope := func(deptID string) bool {
		if scopeSet == nil {
			return true
		}
		_, ok := scopeSet[deptID]
		return ok
	}

	memberIDs := map[string]struct{}{}
	for did, users := range snap.deptRoster {
		if inScope(did) {
			for uid := range users {
				memberIDs[uid] = struct{}{}
			}
		}
	}
	// Group reports and daily rows by actor.
	reportsByActor := map[string][]reportRow{}
	dailyByActor := map[string][]dailyRow{}
	unknownActors := map[string]string{}
	for _, r := range snap.reports {
		if !inScope(r.key.deptID) {
			continue
		}
		ak := actorKey(r.key)
		reportsByActor[ak] = append(reportsByActor[ak], r)
		if r.key.userID != "" {
			memberIDs[r.key.userID] = struct{}{}
		} else {
			unknownActors[ak] = r.key.subject
		}
	}
	for _, dl := range snap.daily {
		if !inScope(dl.key.deptID) {
			continue
		}
		ak := actorKey(dl.key)
		dailyByActor[ak] = append(dailyByActor[ak], dl)
	}

	sortedUsers := make([]string, 0, len(memberIDs))
	for uid := range memberIDs {
		sortedUsers = append(sortedUsers, uid)
	}
	sort.Strings(sortedUsers)

	buildCells := func(reps []reportRow, dls []dailyRow) []MemberFeatureCell {
		cells := make([]MemberFeatureCell, 0, len(features))
		for _, f := range features {
			supported := map[reportKey]bool{}
			var uses int64
			days := map[string]struct{}{}
			covered := false
			for _, dl := range dls {
				if dl.feature != f {
					continue
				}
				covered = true
				supported[dl.key] = true
				uses += dl.uses
				if dl.uses > 0 {
					days[dl.key.day] = struct{}{}
				}
			}
			partial := false
			if covered {
				for _, r := range reps {
					if !supported[r.key] {
						partial = true
						break
					}
				}
			}
			cells = append(cells, MemberFeatureCell{
				Feature:    f,
				Uses:       uses,
				ActiveDays: len(days),
				Covered:    covered,
				Partial:    partial,
			})
		}
		return cells
	}

	for _, uid := range sortedUsers {
		u := snap.users[uid]
		ak := "u:" + uid
		reps := reportsByActor[ak]
		dls := dailyByActor[ak]
		devs := map[string]struct{}{}
		for _, r := range reps {
			devs[r.key.projectID+":"+r.key.deviceHex] = struct{}{}
		}
		resp.Rows = append(resp.Rows, MemberUsageRow{
			UserID:         u.id,
			UserName:       u.name,
			DepartmentID:   u.deptID,
			DepartmentName: snap.depts[u.deptID].name,
			Status:         u.status,
			Reported:       len(reps) > 0,
			DeviceCount:    len(devs),
			Cells:          buildCells(reps, dls),
		})
	}

	var unkKeys []string
	for ak := range unknownActors {
		unkKeys = append(unkKeys, ak)
	}
	sort.Strings(unkKeys)
	for _, ak := range unkKeys {
		reps := reportsByActor[ak]
		dls := dailyByActor[ak]
		devs := map[string]struct{}{}
		for _, r := range reps {
			devs[r.key.projectID+":"+r.key.deviceHex] = struct{}{}
		}
		resp.Rows = append(resp.Rows, MemberUsageRow{
			UserID:         "",
			UserName:       unknownActors[ak],
			DepartmentID:   UnknownDeptID,
			DepartmentName: "Unknown attribution",
			Status:         "unmatched",
			Reported:       true,
			DeviceCount:    len(devs),
			Cells:          buildCells(reps, dls),
		})
	}
	return resp, nil
}

func QueryUsageCalendar(ctx context.Context, db *sql.DB, uq UsageQuery, now time.Time) (CalendarResponse, error) {
	if uq.Feature == "" {
		return CalendarResponse{}, platform.ErrInvalidJSON
	}
	snap, err := loadUsageSnapshot(ctx, db, uq, now)
	if err != nil {
		return CalendarResponse{}, err
	}

	var scopeSet map[string]struct{}
	resp := CalendarResponse{
		From:         snap.fromDay,
		To:           snap.toDay,
		Days:         uq.Days,
		Feature:      uq.Feature,
		DepartmentID: uq.DepartmentID,
		UserID:       uq.UserID,
		SelectedDay:  uq.Day,
		Calendar:     make([]CalendarDay, 0, uq.Days),
	}
	if uq.DepartmentID == UnknownDeptID {
		resp.DepartmentName = "Unknown attribution"
		scopeSet = map[string]struct{}{"": {}}
	} else if uq.DepartmentID != "" {
		if d, ok := snap.depts[uq.DepartmentID]; ok {
			resp.DepartmentName = d.name
		}
		scopeSet = snap.subtreeDepts(uq.DepartmentID, uq.IncludeSubtree)
	}
	if uq.UserID != "" {
		if u, ok := snap.users[uq.UserID]; ok {
			resp.UserName = u.name
		}
	}

	inScope := func(deptID string) bool {
		if scopeSet == nil {
			return true
		}
		_, ok := scopeSet[deptID]
		return ok
	}

	rosterSet := map[string]struct{}{}
	for did, users := range snap.deptRoster {
		if inScope(did) {
			for uid := range users {
				rosterSet[uid] = struct{}{}
			}
		}
	}
	var scopeReports []reportRow
	reportsByDay := map[string][]reportRow{}
	for _, r := range snap.reports {
		if !inScope(r.key.deptID) {
			continue
		}
		scopeReports = append(scopeReports, r)
		reportsByDay[r.key.day] = append(reportsByDay[r.key.day], r)
	}
	var scopeDaily []dailyRow
	dailyByDay := map[string][]dailyRow{}
	for _, dl := range snap.daily {
		if !inScope(dl.key.deptID) {
			continue
		}
		scopeDaily = append(scopeDaily, dl)
		dailyByDay[dl.key.day] = append(dailyByDay[dl.key.day], dl)
	}

	rosterCount := len(rosterSet)
	if uq.UserID != "" {
		if _, ok := snap.users[uq.UserID]; ok {
			rosterCount = 1
		}
	}
	resp.Summary = computeCell(uq.Feature, rosterCount, scopeReports, scopeDaily)

	startDay, _ := time.Parse(time.DateOnly, snap.fromDay)
	for i := range uq.Days {
		d := startDay.AddDate(0, 0, i).Format(time.DateOnly)
		c := computeCell(uq.Feature, rosterCount, reportsByDay[d], dailyByDay[d])
		resp.Calendar = append(resp.Calendar, CalendarDay{
			Day:          d,
			Uses:         c.Uses,
			Users:        c.Users,
			CoveredUsers: c.CoveredUsers,
			RosterUsers:  rosterCount,
			Partial:      c.Partial,
			HasData:      c.HasData,
		})
	}

	if uq.Day != "" && uq.Day >= snap.fromDay && uq.Day <= snap.toDay {
		memberIDs := map[string]struct{}{}
		for uid := range rosterSet {
			memberIDs[uid] = struct{}{}
		}
		dayReps := map[string][]reportRow{}
		dayDls := map[string][]dailyRow{}
		for _, r := range reportsByDay[uq.Day] {
			ak := actorKey(r.key)
			dayReps[ak] = append(dayReps[ak], r)
			if r.key.userID != "" {
				memberIDs[r.key.userID] = struct{}{}
			}
		}
		for _, dl := range dailyByDay[uq.Day] {
			ak := actorKey(dl.key)
			dayDls[ak] = append(dayDls[ak], dl)
		}
		sorted := make([]string, 0, len(memberIDs))
		for uid := range memberIDs {
			sorted = append(sorted, uid)
		}
		sort.Strings(sorted)
		resp.DayDetail = make([]CalendarDayMember, 0, len(sorted))
		for _, uid := range sorted {
			u := snap.users[uid]
			ak := "u:" + uid
			reps := dayReps[ak]
			dls := dayDls[ak]
			supported := map[reportKey]bool{}
			var uses int64
			covered := false
			for _, dl := range dls {
				covered = true
				supported[dl.key] = true
				uses += dl.uses
			}
			partial := false
			if covered {
				for _, r := range reps {
					if !supported[r.key] {
						partial = true
						break
					}
				}
			}
			state := "unknown"
			if covered {
				if uses > 0 {
					state = "used"
				} else if partial {
					state = "partial"
				} else {
					state = "zero"
				}
			}
			resp.DayDetail = append(resp.DayDetail, CalendarDayMember{
				UserID:         u.id,
				UserName:       u.name,
				DepartmentName: snap.depts[u.deptID].name,
				Uses:           uses,
				State:          state,
			})
		}
	}
	return resp, nil
}
