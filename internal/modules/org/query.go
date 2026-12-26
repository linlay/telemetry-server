package org

import (
	"context"
	"database/sql"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/linlay/error-hub-server/internal/modules/profile"
	"github.com/linlay/error-hub-server/internal/platform"
)

var osVersionPrefix = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,63}$`)

type DepartmentNode struct {
	ID            string `json:"id"`
	ParentID      string `json:"parentId"`
	Name          string `json:"name"`
	DirectUsers   int    `json:"directUsers"`
	SubtreeUsers  int    `json:"subtreeUsers"`
	ActiveUsers   int    `json:"activeUsers"`
	UpdatedAt     int64  `json:"updatedAt"`
}

type DepartmentsResponse struct {
	ConfiguredIssuer string           `json:"configuredIssuer"`
	Items            []DepartmentNode `json:"items"`
}

func ListDepartments(ctx context.Context, db *sql.DB, configuredIssuer string) (DepartmentsResponse, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return DepartmentsResponse{}, err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `
		WITH RECURSIVE tree(root, id) AS (
			SELECT id, id FROM org_department
			UNION ALL
			SELECT t.root, d.id FROM tree t JOIN org_department d ON d.parent_id = t.id
		),
		direct AS (
			SELECT department_id, count(*) AS total, count(*) FILTER (WHERE status='active') AS active
			FROM org_user GROUP BY department_id
		),
		sub AS (
			SELECT t.root AS department_id, count(u.id) AS total
			FROM tree t LEFT JOIN org_user u ON u.department_id = t.id
			GROUP BY t.root
		)
		SELECT d.id, d.parent_id, d.name, coalesce(dir.total,0), coalesce(sub.total,0), coalesce(dir.active,0), d.updated_at
		FROM org_department d
		LEFT JOIN direct dir ON dir.department_id = d.id
		LEFT JOIN sub ON sub.department_id = d.id
		ORDER BY d.parent_id, d.id`)
	if err != nil {
		return DepartmentsResponse{}, err
	}
	defer rows.Close()
	if configuredIssuer == "" {
		configuredIssuer = DefaultIssuer
	}
	out := DepartmentsResponse{ConfiguredIssuer: configuredIssuer, Items: []DepartmentNode{}}
	for rows.Next() {
		var n DepartmentNode
		if err = rows.Scan(&n.ID, &n.ParentID, &n.Name, &n.DirectUsers, &n.SubtreeUsers, &n.ActiveUsers, &n.UpdatedAt); err != nil {
			return DepartmentsResponse{}, err
		}
		out.Items = append(out.Items, n)
	}
	return out, rows.Err()
}

type UserDevice struct {
	ProjectID          string `json:"projectId"`
	ProjectName        string `json:"projectName"`
	ProjectEnvironment string `json:"projectEnvironment"`
	InstallationID     string `json:"installationId"`
	OS                 string `json:"os"`
	OSVersion          string `json:"osVersion"`
	Version            string `json:"version"`
	DesktopVersion     string `json:"desktopVersion"`
	Arch               string `json:"arch"`
	DeploymentMode     string `json:"deploymentMode"`
	Channel            string `json:"channel"`
	LastSeen           int64  `json:"lastSeen"`
	BoundAt            int64  `json:"boundAt"`
}

type DirectoryUser struct {
	ID             string       `json:"id"`
	Name           string       `json:"name"`
	DepartmentID   string       `json:"departmentId"`
	DepartmentName string       `json:"departmentName"`
	SSOIssuer      string       `json:"ssoIssuer"`
	SSOSubject     string       `json:"ssoSubject"`
	Status         string       `json:"status"`
	MatchedDevices int          `json:"matchedDevices"`
	LatestSeen     int64        `json:"latestSeen,omitempty"`
	Devices        []UserDevice `json:"devices"`
}

type DepartmentCoverage struct {
	DepartmentID string `json:"departmentId"`
	Name         string `json:"name"`
	Status       string `json:"status"`
	DesktopOnly  int    `json:"desktopOnly"`
	Both         int    `json:"both"`
	MobileOnly   int    `json:"mobileOnly"`
	NoProfile    int    `json:"noProfile"`
}

type DirectorySummary struct {
	Coverage            []DepartmentCoverage `json:"coverage"`
	TotalUsers          int                  `json:"totalUsers"`
	BoundUsers          int                  `json:"boundUsers"`
	MatchedDevices      int                  `json:"matchedDevices"`
	UsersWithoutProfile int                  `json:"usersWithoutProfile"`
	UnboundDevices      int                  `json:"unboundDevices"`
	UnmatchedBindings   int                  `json:"unmatchedBindings"`
}

type DirectoryPage struct {
	Items    []DirectoryUser  `json:"items"`
	Total    int              `json:"total"`
	Page     int              `json:"page"`
	PageSize int              `json:"pageSize"`
	Summary  DirectorySummary `json:"summary"`
}

type DirectoryQuery struct {
	ProjectID      string
	DepartmentID   string
	IncludeSubtree bool
	Search         string
	Status         string
	OS             string
	OSVersion      string
	Version        string
	DesktopVersion string
	Arch           string
	DeploymentMode string
	Channel        string
	Days           int
	HasProfile     string
	Page           int
	PageSize       int
}

func ParseDirectoryQuery(q url.Values, projectID string) (DirectoryQuery, error) {
	dq := DirectoryQuery{
		ProjectID:      projectID,
		IncludeSubtree: true,
		Page:           1,
		PageSize:       20,
	}
	for key, values := range q {
		if len(values) != 1 || values[0] == "" {
			return DirectoryQuery{}, platform.ErrInvalidJSON
		}
		v := values[0]
		switch key {
		case "scope":
			if v != "all" {
				return DirectoryQuery{}, platform.ErrInvalidJSON
			}
		case "departmentId":
			if !IDPattern.MatchString(v) {
				return DirectoryQuery{}, platform.ErrInvalidJSON
			}
			dq.DepartmentID = v
		case "includeSubtree":
			if v != "true" && v != "false" {
				return DirectoryQuery{}, platform.ErrInvalidJSON
			}
			dq.IncludeSubtree = v == "true"
		case "q":
			if len(v) > 64 || strings.ContainsRune(v, 0) {
				return DirectoryQuery{}, platform.ErrInvalidJSON
			}
			dq.Search = strings.TrimSpace(v)
			if dq.Search == "" {
				return DirectoryQuery{}, platform.ErrInvalidJSON
			}
		case "status":
			if v != "active" && v != "inactive" {
				return DirectoryQuery{}, platform.ErrInvalidJSON
			}
			dq.Status = v
		case "os":
			if !profile.ValidOS(v) {
				return DirectoryQuery{}, platform.ErrInvalidJSON
			}
			dq.OS = v
		case "osVersion":
			if !osVersionPrefix.MatchString(v) {
				return DirectoryQuery{}, platform.ErrInvalidJSON
			}
			dq.OSVersion = v
		case "version":
			if !profile.ValidVersion(v) {
				return DirectoryQuery{}, platform.ErrInvalidJSON
			}
			dq.Version = v
		case "desktopVersion":
			if v != profile.MissingDesktopVersion && !profile.ValidVersion(v) {
				return DirectoryQuery{}, platform.ErrInvalidJSON
			}
			dq.DesktopVersion = v
		case "arch":
			if !slices.Contains([]string{"arm64", "x64", "amd64", "unknown"}, v) {
				return DirectoryQuery{}, platform.ErrInvalidJSON
			}
			dq.Arch = v
		case "deploymentMode":
			if !profile.ValidMode(v) {
				return DirectoryQuery{}, platform.ErrInvalidJSON
			}
			dq.DeploymentMode = v
		case "channel":
			if !slices.Contains([]string{"stable", "beta", "canary", "internal"}, v) {
				return DirectoryQuery{}, platform.ErrInvalidJSON
			}
			dq.Channel = v
		case "days":
			n, err := strconv.Atoi(v)
			if err != nil || (n != 1 && n != 7 && n != 30 && n != 90) {
				return DirectoryQuery{}, platform.ErrInvalidJSON
			}
			dq.Days = n
		case "hasProfile":
			if v != "yes" && v != "no" {
				return DirectoryQuery{}, platform.ErrInvalidJSON
			}
			dq.HasProfile = v
		case "page":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 100000 {
				return DirectoryQuery{}, platform.ErrInvalidJSON
			}
			dq.Page = n
		case "pageSize":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 100 {
				return DirectoryQuery{}, platform.ErrInvalidJSON
			}
			dq.PageSize = n
		default:
			return DirectoryQuery{}, platform.ErrInvalidJSON
		}
	}
	return dq, nil
}

func (dq DirectoryQuery) hasDeviceFilter() bool {
	return dq.OS != "" || dq.OSVersion != "" || dq.Version != "" || dq.DesktopVersion != "" ||
		dq.Arch != "" || dq.DeploymentMode != "" || dq.Channel != "" || dq.Days != 0
}

func deviceFilterSQL(dq DirectoryQuery, now time.Time) (string, []any) {
	where := ""
	var args []any
	if dq.ProjectID != "" {
		where += " AND cp.project_id=?"
		args = append(args, dq.ProjectID)
	}
	if dq.OS != "" {
		where += " AND cp.os=?"
		args = append(args, dq.OS)
	}
	if dq.OSVersion != "" {
		where += " AND substr(cp.os_version,1,length(?))=?"
		args = append(args, dq.OSVersion, dq.OSVersion)
	}
	if dq.Version != "" {
		where += " AND cp.version=?"
		args = append(args, dq.Version)
	}
	if dq.DesktopVersion != "" {
		if dq.DesktopVersion == profile.MissingDesktopVersion {
			where += " AND " + profile.DesktopVersionExpr + "=''"
		} else {
			where += " AND " + profile.DesktopVersionExpr + "=?"
			args = append(args, dq.DesktopVersion)
		}
	}
	if dq.Arch != "" {
		where += " AND cp.arch=?"
		args = append(args, dq.Arch)
	}
	if dq.DeploymentMode != "" {
		where += " AND cp.deployment_mode=?"
		args = append(args, dq.DeploymentMode)
	}
	if dq.Channel != "" {
		where += " AND cp.channel=?"
		args = append(args, dq.Channel)
	}
	if dq.Days != 0 {
		where += " AND cp.last_seen>?"
		args = append(args, now.UTC().AddDate(0, 0, -dq.Days).UnixMilli())
	}
	return where, args
}

func QueryUsers(ctx context.Context, db *sql.DB, dq DirectoryQuery, now time.Time) (DirectoryPage, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return DirectoryPage{}, err
	}
	defer tx.Rollback()

	devWhere, devArgs := deviceFilterSQL(dq, now)

	var ctes []string
	var baseArgs []any
	if dq.DepartmentID != "" {
		if dq.IncludeSubtree {
			ctes = append(ctes, `dept_scope(id) AS (
				SELECT id FROM org_department WHERE id=?
				UNION ALL
				SELECT d.id FROM org_department d JOIN dept_scope s ON d.parent_id=s.id
			)`)
		} else {
			ctes = append(ctes, `dept_scope(id) AS (SELECT id FROM org_department WHERE id=?)`)
		}
		baseArgs = append(baseArgs, dq.DepartmentID)
	}
	ctes = append(ctes, `matched_devices AS (
		SELECT u.id AS user_id, cp.project_id, p.name AS project_name, p.environment AS project_env,
			substr(lower(hex(cp.device_hash)),1,12) AS device_id,
			cp.os, cp.os_version, cp.version, `+profile.DesktopVersionExpr+` AS desktop_version,
			cp.arch, cp.deployment_mode, cp.channel, cp.last_seen, b.bound_at
		FROM client_profile cp
		JOIN projects p ON p.id=cp.project_id
		JOIN installation_binding b ON b.project_id=cp.project_id AND b.device_hash=cp.device_hash AND b.unbound_at IS NULL
		JOIN org_user u ON u.sso_issuer=b.sso_issuer AND u.sso_subject=b.sso_subject
		WHERE 1=1`+devWhere+`
	)`)
	baseArgs = append(baseArgs, devArgs...)

	cte := "WITH RECURSIVE " + strings.Join(ctes, ", ") + " "

	userWhere := ` FROM org_user u JOIN org_department d ON d.id=u.department_id
 LEFT JOIN (SELECT user_id, count(*) AS cnt, max(last_seen) AS latest,
 max(os IN ('ios','android')) AS mobile, max(os NOT IN ('ios','android')) AS desktop
 FROM matched_devices GROUP BY user_id) md ON md.user_id=u.id WHERE 1=1`
	var userArgs []any
	if dq.DepartmentID != "" {
		userWhere += " AND u.department_id IN (SELECT id FROM dept_scope)"
	}
	if dq.Status != "" {
		userWhere += " AND u.status=?"
		userArgs = append(userArgs, dq.Status)
	}
	if dq.Search != "" {
		userWhere += " AND (instr(lower(u.id),lower(?))>0 OR instr(lower(u.name),lower(?))>0 OR instr(lower(u.sso_subject),lower(?))>0 OR instr(lower(d.name),lower(?))>0)"
		userArgs = append(userArgs, dq.Search, dq.Search, dq.Search, dq.Search)
	}
	if dq.HasProfile == "yes" || (dq.HasProfile == "" && dq.hasDeviceFilter()) {
		userWhere += " AND coalesce(md.cnt,0)>0"
	} else if dq.HasProfile == "no" {
		userWhere += " AND coalesce(md.cnt,0)=0"
	}

	allArgs := append(append([]any(nil), baseArgs...), userArgs...)
	page := DirectoryPage{Items: []DirectoryUser{}, Page: dq.Page, PageSize: dq.PageSize}
	// Each member belongs to one direct department, even in a subtree query.
	// Group after reducing all matching installations to one row per member.
	coverage, err := tx.QueryContext(ctx, cte+`SELECT d.id, d.name, u.status,
 count(*) FILTER (WHERE md.desktop AND NOT md.mobile),
 count(*) FILTER (WHERE md.desktop AND md.mobile),
 count(*) FILTER (WHERE md.mobile AND NOT md.desktop),
 count(*) FILTER (WHERE md.cnt IS NULL), coalesce(sum(md.cnt),0)`+userWhere+
		" GROUP BY d.id, u.status ORDER BY count(*) DESC,d.id,u.status", allArgs...)
	if err != nil {
		return DirectoryPage{}, err
	}
	defer coverage.Close()
	page.Summary.Coverage = []DepartmentCoverage{}
	for coverage.Next() {
		var c DepartmentCoverage
		var devices int
		if err = coverage.Scan(&c.DepartmentID, &c.Name, &c.Status, &c.DesktopOnly, &c.Both, &c.MobileOnly, &c.NoProfile, &devices); err != nil {
			return DirectoryPage{}, err
		}
		page.Summary.Coverage = append(page.Summary.Coverage, c)
		page.Summary.BoundUsers += c.DesktopOnly + c.Both + c.MobileOnly
		page.Summary.UsersWithoutProfile += c.NoProfile
		page.Summary.MatchedDevices += devices
	}
	if err = coverage.Err(); err != nil {
		return DirectoryPage{}, err
	}
	page.Total = page.Summary.BoundUsers + page.Summary.UsersWithoutProfile
	page.Summary.TotalUsers = page.Total

	// Coverage counts across matching profiles in scope (unbound + unmatched bindings).
	covSQL := `SELECT
 count(*) FILTER (WHERE b.seq IS NULL),
 count(*) FILTER (WHERE b.seq IS NOT NULL AND u.id IS NULL)
 FROM client_profile cp
 JOIN projects p ON p.id=cp.project_id
 LEFT JOIN installation_binding b ON b.project_id=cp.project_id AND b.device_hash=cp.device_hash AND b.unbound_at IS NULL
 LEFT JOIN org_user u ON u.sso_issuer=b.sso_issuer AND u.sso_subject=b.sso_subject
 WHERE 1=1` + devWhere
	if err = tx.QueryRowContext(ctx, covSQL, devArgs...).Scan(&page.Summary.UnboundDevices, &page.Summary.UnmatchedBindings); err != nil {
		return DirectoryPage{}, err
	}

	offset := int64(dq.Page-1) * int64(dq.PageSize)
	listArgs := append(append([]any(nil), allArgs...), dq.PageSize, offset)
	rows, err := tx.QueryContext(ctx, cte+`SELECT u.id,u.name,u.department_id,d.name,u.sso_issuer,u.sso_subject,u.status,coalesce(md.cnt,0),coalesce(md.latest,0)`+
		userWhere+` ORDER BY coalesce(md.latest,0) DESC, u.id ASC LIMIT ? OFFSET ?`, listArgs...)
	if err != nil {
		return DirectoryPage{}, err
	}
	userIndex := map[string]int{}
	var pageUserIDs []string
	for rows.Next() {
		var u DirectoryUser
		if err = rows.Scan(&u.ID, &u.Name, &u.DepartmentID, &u.DepartmentName, &u.SSOIssuer, &u.SSOSubject, &u.Status, &u.MatchedDevices, &u.LatestSeen); err != nil {
			rows.Close()
			return DirectoryPage{}, err
		}
		u.Devices = []UserDevice{}
		userIndex[u.ID] = len(page.Items)
		pageUserIDs = append(pageUserIDs, u.ID)
		page.Items = append(page.Items, u)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return DirectoryPage{}, err
	}
	rows.Close()

	if len(pageUserIDs) > 0 {
		placeholders := strings.Repeat("?,", len(pageUserIDs))
		placeholders = placeholders[:len(placeholders)-1]
		dArgs := append(append([]any(nil), baseArgs...), toAnySlice(pageUserIDs)...)
		dRows, err := tx.QueryContext(ctx, cte+`SELECT user_id,project_id,project_name,project_env,device_id,os,os_version,version,desktop_version,arch,deployment_mode,channel,last_seen,bound_at
 FROM matched_devices WHERE user_id IN (`+placeholders+`) ORDER BY last_seen DESC, project_id, device_id`, dArgs...)
		if err != nil {
			return DirectoryPage{}, err
		}
		defer dRows.Close()
		for dRows.Next() {
			var uid string
			var dev UserDevice
			if err = dRows.Scan(&uid, &dev.ProjectID, &dev.ProjectName, &dev.ProjectEnvironment, &dev.InstallationID, &dev.OS, &dev.OSVersion, &dev.Version, &dev.DesktopVersion, &dev.Arch, &dev.DeploymentMode, &dev.Channel, &dev.LastSeen, &dev.BoundAt); err != nil {
				return DirectoryPage{}, err
			}
			if idx, ok := userIndex[uid]; ok {
				page.Items[idx].Devices = append(page.Items[idx].Devices, dev)
			}
		}
		if err = dRows.Err(); err != nil {
			return DirectoryPage{}, err
		}
	}
	return page, nil
}

func toAnySlice(xs []string) []any {
	out := make([]any, len(xs))
	for i, s := range xs {
		out[i] = s
	}
	return out
}

type UserHistoryEntry struct {
	DepartmentID   string `json:"departmentId"`
	DepartmentName string `json:"departmentName"`
	Status         string `json:"status"`
	EffectiveFrom  int64  `json:"effectiveFrom"`
	EffectiveTo    *int64 `json:"effectiveTo,omitempty"`
}

type BindingRecord struct {
	ProjectID          string `json:"projectId"`
	ProjectName        string `json:"projectName"`
	ProjectEnvironment string `json:"projectEnvironment"`
	InstallationID     string `json:"installationId"`
	Source             string `json:"source"`
	BoundAt            int64  `json:"boundAt"`
	UnboundAt          *int64 `json:"unboundAt,omitempty"`
	HasProfile         bool   `json:"hasProfile"`
	OS                 string `json:"os,omitempty"`
	OSVersion          string `json:"osVersion,omitempty"`
	Version            string `json:"version,omitempty"`
	DesktopVersion     string `json:"desktopVersion,omitempty"`
	Arch               string `json:"arch,omitempty"`
	LastSeen           int64  `json:"lastSeen,omitempty"`
}

type UserDetail struct {
	ID             string             `json:"id"`
	Name           string             `json:"name"`
	DepartmentID   string             `json:"departmentId"`
	DepartmentName string             `json:"departmentName"`
	SSOIssuer      string             `json:"ssoIssuer"`
	SSOSubject     string             `json:"ssoSubject"`
	Status         string             `json:"status"`
	History        []UserHistoryEntry `json:"history"`
	Bindings       []BindingRecord    `json:"bindings"`
}

func GetUserDetail(ctx context.Context, db *sql.DB, id string) (UserDetail, error) {
	if !IDPattern.MatchString(id) {
		return UserDetail{}, sql.ErrNoRows
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return UserDetail{}, err
	}
	defer tx.Rollback()

	out := UserDetail{History: []UserHistoryEntry{}, Bindings: []BindingRecord{}}
	err = tx.QueryRowContext(ctx, `SELECT u.id,u.name,u.department_id,d.name,u.sso_issuer,u.sso_subject,u.status
 FROM org_user u JOIN org_department d ON d.id=u.department_id WHERE u.id=?`, id).
		Scan(&out.ID, &out.Name, &out.DepartmentID, &out.DepartmentName, &out.SSOIssuer, &out.SSOSubject, &out.Status)
	if err != nil {
		return UserDetail{}, err
	}

	hRows, err := tx.QueryContext(ctx, `SELECT h.department_id,d.name,h.status,h.effective_from,h.effective_to
 FROM org_user_history h JOIN org_department d ON d.id=h.department_id
 WHERE h.user_id=? ORDER BY h.seq DESC LIMIT 50`, id)
	if err != nil {
		return UserDetail{}, err
	}
	for hRows.Next() {
		var h UserHistoryEntry
		var to sql.NullInt64
		if err = hRows.Scan(&h.DepartmentID, &h.DepartmentName, &h.Status, &h.EffectiveFrom, &to); err != nil {
			hRows.Close()
			return UserDetail{}, err
		}
		if to.Valid {
			v := to.Int64
			h.EffectiveTo = &v
		}
		out.History = append(out.History, h)
	}
	if err = hRows.Err(); err != nil {
		hRows.Close()
		return UserDetail{}, err
	}
	hRows.Close()

	bRows, err := tx.QueryContext(ctx, `SELECT b.project_id,p.name,p.environment,substr(lower(hex(b.device_hash)),1,12),b.source,b.bound_at,b.unbound_at,
 cp.device_hash IS NOT NULL,coalesce(cp.os,''),coalesce(cp.os_version,''),coalesce(cp.version,''),
 CASE WHEN cp.device_hash IS NOT NULL THEN `+profile.DesktopVersionExpr+` ELSE '' END,
 coalesce(cp.arch,''),coalesce(cp.last_seen,0)
 FROM installation_binding b
 JOIN projects p ON p.id=b.project_id
 LEFT JOIN client_profile cp ON cp.project_id=b.project_id AND cp.device_hash=b.device_hash
 WHERE b.sso_issuer=? AND b.sso_subject=?
 ORDER BY b.unbound_at IS NOT NULL, b.bound_at DESC LIMIT 100`, out.SSOIssuer, out.SSOSubject)
	if err != nil {
		return UserDetail{}, err
	}
	defer bRows.Close()
	for bRows.Next() {
		var br BindingRecord
		var unbound sql.NullInt64
		if err = bRows.Scan(&br.ProjectID, &br.ProjectName, &br.ProjectEnvironment, &br.InstallationID, &br.Source, &br.BoundAt, &unbound,
			&br.HasProfile, &br.OS, &br.OSVersion, &br.Version, &br.DesktopVersion, &br.Arch, &br.LastSeen); err != nil {
			return UserDetail{}, err
		}
		if unbound.Valid {
			v := unbound.Int64
			br.UnboundAt = &v
		}
		out.Bindings = append(out.Bindings, br)
	}
	return out, bRows.Err()
}
