package profile

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/linlay/error-hub-server/internal/platform"
)

const (
	DeviceIDHexLen        = 12
	MissingDesktopVersion = "__missing__"
)

var (
	devicePrefixPattern = regexp.MustCompile(`^[a-f0-9]{1,12}$`)
	osVersionPrefix     = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,63}$`)
	orgIDPattern        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// DesktopVersionExpr resolves the Desktop component version, falling back to
// the project version only for the fixed desktop main project.
const DesktopVersionExpr = `coalesce(json_extract(cp.component_versions,'$.desktop'), CASE WHEN p.kind='client' AND p.environment='' AND p.name='desktop' THEN cp.version ELSE '' END)`

type DeviceItem struct {
	ProjectID          string            `json:"projectId"`
	ProjectName        string            `json:"projectName"`
	ProjectEnvironment string            `json:"projectEnvironment"`
	ProjectKind        string            `json:"projectKind"`
	ProjectEnabled     bool              `json:"projectEnabled"`
	InstallationID     string            `json:"installationId"`
	DeviceName         string            `json:"deviceName,omitempty"`
	DeploymentMode     string            `json:"deploymentMode"`
	Channel            string            `json:"channel"`
	Version            string            `json:"version"`
	DesktopVersion     string            `json:"desktopVersion"`
	OS                 string            `json:"os"`
	OSVersion          string            `json:"osVersion"`
	Arch               string            `json:"arch"`
	MemoryGB           *int              `json:"memoryGB,omitempty"`
	Components         map[string]string `json:"components,omitempty"`
	Toolchains         map[string]string `json:"toolchains,omitempty"`
	Hardware           Hardware          `json:"hardware,omitempty"`
	FirstSeen          int64             `json:"firstSeen"`
	LastSeen           int64             `json:"lastSeen"`
	UserID             string            `json:"userId,omitempty"`
	UserName           string            `json:"userName,omitempty"`
	UserStatus         string            `json:"userStatus,omitempty"`
	DepartmentID       string            `json:"departmentId,omitempty"`
	DepartmentName     string            `json:"departmentName,omitempty"`
	SSOSubject         string            `json:"ssoSubject,omitempty"`
	BindingStatus      string            `json:"bindingStatus,omitempty"`
	BoundAt            int64             `json:"boundAt,omitempty"`
}

type DeviceSummary struct {
	Total           int   `json:"total"`
	Systems         []Bin `json:"systems"`
	OSVersions      []Bin `json:"osVersions"`
	DesktopVersions []Bin `json:"desktopVersions"`
	DesktopByOS     []Bin `json:"desktopByOS"`
	Versions        []Bin `json:"versions"`
	Architectures   []Bin `json:"architectures"`
	BoundUsers      *int  `json:"boundUsers,omitempty"`
	UnboundDevices  *int  `json:"unboundDevices,omitempty"`
}

type DeviceFacets struct {
	Versions        []string `json:"versions"`
	DesktopVersions []string `json:"desktopVersions"`
	OSVersions      []Bin    `json:"osVersions"`
}

type DevicePage struct {
	Items    []DeviceItem  `json:"items"`
	Total    int           `json:"total"`
	Page     int           `json:"page"`
	PageSize int           `json:"pageSize"`
	Summary  DeviceSummary `json:"summary"`
	Facets   DeviceFacets  `json:"facets"`
}

type DeviceQuery struct {
	ProjectID      string
	IncludeOrg     bool
	Prefix         string
	Version        string
	DesktopVersion string
	OS             string
	OSVersion      string
	Arch           string
	DeploymentMode string
	Channel        string
	Days           int
	From           *int64
	To             *int64
	DepartmentID   string
	IncludeSubtree bool
	UserQuery      string
	Binding        string
	Page           int
	PageSize       int
}

// ParseDeviceQuery validates query parameters for GET /admin/profiles/devices.
// Unknown keys, duplicate parameters, and invalid ranges return ErrInvalidJSON.
func ParseDeviceQuery(q url.Values, projectID string, includeOrg bool) (DeviceQuery, error) {
	dq := DeviceQuery{
		ProjectID:      projectID,
		IncludeOrg:     includeOrg,
		IncludeSubtree: true,
		Page:           1,
		PageSize:       20,
	}
	for key, values := range q {
		if len(values) != 1 {
			return DeviceQuery{}, platform.ErrInvalidJSON
		}
		value := values[0]
		if value == "" {
			return DeviceQuery{}, platform.ErrInvalidJSON
		}
		switch key {
		case "scope":
			if value != "all" {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
		case "prefix":
			lower := strings.ToLower(value)
			if !devicePrefixPattern.MatchString(lower) {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
			dq.Prefix = lower
		case "version":
			if !ValidVersion(value) {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
			dq.Version = value
		case "desktopVersion":
			if value != MissingDesktopVersion && !ValidVersion(value) {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
			dq.DesktopVersion = value
		case "os":
			if !ValidOS(value) {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
			dq.OS = value
		case "osVersion":
			if !osVersionPrefix.MatchString(value) {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
			dq.OSVersion = value
		case "arch":
			if !slices.Contains([]string{"arm64", "x64", "amd64", "unknown"}, value) {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
			dq.Arch = value
		case "deploymentMode":
			if !ValidMode(value) {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
			dq.DeploymentMode = value
		case "channel":
			if !slices.Contains([]string{"stable", "beta", "canary", "internal"}, value) {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
			dq.Channel = value
		case "days":
			n, err := strconv.Atoi(value)
			if err != nil || (n != 1 && n != 7 && n != 30 && n != 90) {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
			dq.Days = n
		case "from":
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n < 0 {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
			dq.From = &n
		case "to":
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n < 0 {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
			dq.To = &n
		case "page":
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 || n > 100000 {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
			dq.Page = n
		case "pageSize":
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 || n > 100 {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
			dq.PageSize = n
		case "departmentId":
			if !includeOrg || !orgIDPattern.MatchString(value) {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
			dq.DepartmentID = value
		case "includeSubtree":
			if !includeOrg || (value != "true" && value != "false") {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
			dq.IncludeSubtree = value == "true"
		case "userQuery":
			if !includeOrg || len(value) > 64 || strings.ContainsRune(value, 0) {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
			dq.UserQuery = strings.TrimSpace(value)
			if dq.UserQuery == "" {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
		case "binding":
			if !includeOrg || !slices.Contains([]string{"bound", "unbound", "unmatched"}, value) {
				return DeviceQuery{}, platform.ErrInvalidJSON
			}
			dq.Binding = value
		default:
			return DeviceQuery{}, platform.ErrInvalidJSON
		}
	}
	if dq.Days != 0 && (dq.From != nil || dq.To != nil) {
		return DeviceQuery{}, platform.ErrInvalidJSON
	}
	if dq.From != nil && dq.To != nil && *dq.From >= *dq.To {
		return DeviceQuery{}, platform.ErrInvalidJSON
	}
	return dq, nil
}

func redactHardware(h Hardware, includeFull bool) (Hardware, *int) {
	var mem *int
	if v, ok := h["memoryGB"]; ok {
		if n, ok := v.(float64); ok && n >= 1 {
			m := int(n)
			mem = &m
		}
	}
	if len(h) == 0 {
		return nil, mem
	}
	if includeFull {
		return h, mem
	}
	out := Hardware{}
	for _, key := range []string{"memoryGB", "diskFreeBucket", "cpuCores"} {
		if v, ok := h[key]; ok {
			out[key] = v
		}
	}
	if len(out) == 0 {
		return nil, mem
	}
	return out, mem
}

func buildDeviceFrom(dq DeviceQuery, now time.Time) (cte, from string, args []any) {
	var ctes []string
	if dq.IncludeOrg && dq.DepartmentID != "" {
		if dq.IncludeSubtree {
			ctes = append(ctes, `dept_scope(id) AS (
				SELECT id FROM org_department WHERE id=?
				UNION ALL
				SELECT d.id FROM org_department d JOIN dept_scope s ON d.parent_id=s.id
			)`)
			args = append(args, dq.DepartmentID)
		} else {
			ctes = append(ctes, `dept_scope(id) AS (SELECT id FROM org_department WHERE id=?)`)
			args = append(args, dq.DepartmentID)
		}
	}
	if len(ctes) > 0 {
		cte = "WITH RECURSIVE " + strings.Join(ctes, ", ") + " "
	}
	from = ` FROM client_profile cp JOIN projects p ON p.id=cp.project_id`
	if dq.IncludeOrg {
		from += `
 LEFT JOIN installation_binding b ON b.project_id=cp.project_id AND b.device_hash=cp.device_hash AND b.unbound_at IS NULL
 LEFT JOIN org_user u ON u.sso_issuer=b.sso_issuer AND u.sso_subject=b.sso_subject
 LEFT JOIN org_department d ON d.id=u.department_id`
	}
	from += " WHERE 1=1"
	if dq.ProjectID != "" {
		from += " AND cp.project_id=?"
		args = append(args, dq.ProjectID)
	}
	if dq.Prefix != "" {
		from += " AND substr(lower(hex(cp.device_hash)),1,length(?))=?"
		args = append(args, dq.Prefix, dq.Prefix)
	}
	if dq.Version != "" {
		from += " AND cp.version=?"
		args = append(args, dq.Version)
	}
	if dq.DesktopVersion != "" {
		if dq.DesktopVersion == MissingDesktopVersion {
			from += " AND " + DesktopVersionExpr + "=''"
		} else {
			from += " AND " + DesktopVersionExpr + "=?"
			args = append(args, dq.DesktopVersion)
		}
	}
	if dq.OS != "" {
		from += " AND cp.os=?"
		args = append(args, dq.OS)
	}
	if dq.OSVersion != "" {
		from += " AND substr(cp.os_version,1,length(?))=?"
		args = append(args, dq.OSVersion, dq.OSVersion)
	}
	if dq.Arch != "" {
		from += " AND cp.arch=?"
		args = append(args, dq.Arch)
	}
	if dq.DeploymentMode != "" {
		from += " AND cp.deployment_mode=?"
		args = append(args, dq.DeploymentMode)
	}
	if dq.Channel != "" {
		from += " AND cp.channel=?"
		args = append(args, dq.Channel)
	}
	if dq.Days != 0 {
		cutoff := now.UTC().AddDate(0, 0, -dq.Days).UnixMilli()
		from += " AND cp.last_seen>?"
		args = append(args, cutoff)
	}
	if dq.From != nil {
		from += " AND cp.last_seen>=?"
		args = append(args, *dq.From)
	}
	if dq.To != nil {
		from += " AND cp.last_seen<?"
		args = append(args, *dq.To)
	}
	if dq.IncludeOrg {
		if dq.DepartmentID != "" {
			from += " AND u.id IS NOT NULL AND u.department_id IN (SELECT id FROM dept_scope)"
		}
		if dq.UserQuery != "" {
			from += " AND (u.id IS NOT NULL AND (instr(lower(u.id),lower(?))>0 OR instr(lower(u.name),lower(?))>0 OR instr(lower(u.sso_subject),lower(?))>0 OR instr(lower(coalesce(d.name,'')),lower(?))>0) OR (b.seq IS NOT NULL AND instr(lower(b.sso_subject),lower(?))>0))"
			args = append(args, dq.UserQuery, dq.UserQuery, dq.UserQuery, dq.UserQuery, dq.UserQuery)
		}
		switch dq.Binding {
		case "bound":
			from += " AND u.id IS NOT NULL"
		case "unbound":
			from += " AND b.seq IS NULL"
		case "unmatched":
			from += " AND b.seq IS NOT NULL AND u.id IS NULL"
		}
	}
	return cte, from, args
}

func QueryDevices(ctx context.Context, db *sql.DB, dq DeviceQuery, now time.Time) (DevicePage, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return DevicePage{}, err
	}
	defer tx.Rollback()

	cte, from, args := buildDeviceFrom(dq, now)
	page := DevicePage{
		Items:    []DeviceItem{},
		Page:     dq.Page,
		PageSize: dq.PageSize,
		Summary: DeviceSummary{
			Systems:         []Bin{},
			OSVersions:      []Bin{},
			DesktopVersions: []Bin{},
			Versions:        []Bin{},
			Architectures:   []Bin{},
		},
		Facets: DeviceFacets{
			Versions:        []string{},
			DesktopVersions: []string{},
			OSVersions:      []Bin{},
		},
	}

	if err = tx.QueryRowContext(ctx, cte+"SELECT count(*)"+from, args...).Scan(&page.Total); err != nil {
		return DevicePage{}, err
	}
	page.Summary.Total = page.Total

	if dq.IncludeOrg {
		var boundUsers, unbound int
		if err = tx.QueryRowContext(ctx, cte+"SELECT count(DISTINCT u.id), count(*) FILTER (WHERE b.seq IS NULL)"+from, args...).Scan(&boundUsers, &unbound); err != nil {
			return DevicePage{}, err
		}
		page.Summary.BoundUsers = &boundUsers
		page.Summary.UnboundDevices = &unbound
	}

	// Summary distributions over the entire filtered result set (independent of pagination).
	for projection, target := range map[string]*[]Bin{
		"cp.os,''":                   &page.Summary.Systems,
		"cp.os,cp.os_version":        &page.Summary.OSVersions,
		"''," + DesktopVersionExpr:   &page.Summary.DesktopVersions,
		"'',cp.version":              &page.Summary.Versions,
		"'',cp.arch":                 &page.Summary.Architectures,
	} {
		*target, err = bins(ctx, tx, cte+"SELECT "+projection+",count(*)"+from+" GROUP BY 1,2 ORDER BY 3 DESC,1,2 LIMIT 200", args...)
		if err != nil {
			return DevicePage{}, err
		}
	}

	// A shared version palette keeps segments comparable across systems. Keep
	// the unreported version separate, and fold the tail rather than dropping it.
	page.Summary.DesktopByOS, err = bins(ctx, tx, `WITH by_os(os,v,n) AS (`+
		cte+"SELECT cp.os,"+DesktopVersionExpr+",count(*)"+from+` GROUP BY 1,2
	), top_versions AS (
		SELECT v FROM by_os WHERE v<>'' GROUP BY v ORDER BY sum(n) DESC,v LIMIT 5
	)
	SELECT os, CASE WHEN v='' OR v IN (SELECT v FROM top_versions) THEN v ELSE 'other' END AS bucket, sum(n)
	FROM by_os GROUP BY os,bucket ORDER BY os,3 DESC,bucket`, args...)
	if err != nil {
		return DevicePage{}, err
	}

	// Unfiltered scope facets so long-tail versions & builds are always discoverable.
	facetWhere := " FROM client_profile cp JOIN projects p ON p.id=cp.project_id WHERE 1=1"
	var facetArgs []any
	if dq.ProjectID != "" {
		facetWhere += " AND cp.project_id=?"
		facetArgs = append(facetArgs, dq.ProjectID)
	}
	if rows, qErr := tx.QueryContext(ctx, "SELECT cp.version FROM"+facetWhere[5:]+" GROUP BY cp.version ORDER BY count(*) DESC, cp.version DESC LIMIT 200", facetArgs...); qErr != nil {
		return DevicePage{}, qErr
	} else {
		for rows.Next() {
			var v string
			if err = rows.Scan(&v); err != nil {
				rows.Close()
				return DevicePage{}, err
			}
			page.Facets.Versions = append(page.Facets.Versions, v)
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return DevicePage{}, err
		}
		rows.Close()
	}
	if rows, qErr := tx.QueryContext(ctx, "SELECT "+DesktopVersionExpr+" AS dv FROM"+facetWhere[5:]+" GROUP BY dv HAVING dv<>'' ORDER BY count(*) DESC, dv DESC LIMIT 200", facetArgs...); qErr != nil {
		return DevicePage{}, qErr
	} else {
		for rows.Next() {
			var v string
			if err = rows.Scan(&v); err != nil {
				rows.Close()
				return DevicePage{}, err
			}
			page.Facets.DesktopVersions = append(page.Facets.DesktopVersions, v)
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return DevicePage{}, err
		}
		rows.Close()
	}
	osFacetWhere := facetWhere
	osFacetArgs := append([]any(nil), facetArgs...)
	if dq.OS != "" {
		osFacetWhere += " AND cp.os=?"
		osFacetArgs = append(osFacetArgs, dq.OS)
	}
	page.Facets.OSVersions, err = bins(ctx, tx, "SELECT cp.os,cp.os_version,count(*)"+osFacetWhere+" GROUP BY cp.os,cp.os_version ORDER BY 3 DESC,1,2 DESC LIMIT 200", osFacetArgs...)
	if err != nil {
		return DevicePage{}, err
	}

	// Paginated items with deterministic tie-breaking on (project_id, device_hash).
	selectCols := `SELECT cp.project_id,p.name,p.environment,p.kind,p.enabled,
 substr(lower(hex(cp.device_hash)),1,12),cp.deployment_mode,cp.channel,cp.version,` + DesktopVersionExpr + `,
 cp.os,cp.os_version,cp.arch,cp.component_versions,cp.toolchains,cp.hardware,cp.first_seen,cp.last_seen`
	if dq.IncludeOrg {
		selectCols += `,cp.device_name,coalesce(u.id,''),coalesce(u.name,''),coalesce(u.status,''),coalesce(u.department_id,''),coalesce(d.name,''),coalesce(b.sso_subject,''),coalesce(b.bound_at,0),b.seq IS NOT NULL`
	}
	offset := int64(dq.Page-1) * int64(dq.PageSize)
	itemArgs := append(append([]any(nil), args...), dq.PageSize, offset)
	rows, err := tx.QueryContext(ctx, cte+selectCols+from+" ORDER BY cp.last_seen DESC, cp.project_id ASC, cp.device_hash ASC LIMIT ? OFFSET ?", itemArgs...)
	if err != nil {
		return DevicePage{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var item DeviceItem
		var compRaw, toolsRaw, hwRaw string
		var hasBinding bool
		dest := []any{
			&item.ProjectID, &item.ProjectName, &item.ProjectEnvironment, &item.ProjectKind, &item.ProjectEnabled,
			&item.InstallationID, &item.DeploymentMode, &item.Channel, &item.Version, &item.DesktopVersion,
			&item.OS, &item.OSVersion, &item.Arch, &compRaw, &toolsRaw, &hwRaw, &item.FirstSeen, &item.LastSeen,
		}
		if dq.IncludeOrg {
			dest = append(dest, &item.DeviceName, &item.UserID, &item.UserName, &item.UserStatus, &item.DepartmentID, &item.DepartmentName, &item.SSOSubject, &item.BoundAt, &hasBinding)
		}
		if err = rows.Scan(dest...); err != nil {
			return DevicePage{}, err
		}
		var comps, tools map[string]string
		_ = json.Unmarshal([]byte(compRaw), &comps)
		_ = json.Unmarshal([]byte(toolsRaw), &tools)
		if len(comps) > 0 {
			item.Components = comps
		}
		if len(tools) > 0 {
			item.Toolchains = tools
		}
		var hw Hardware
		_ = json.Unmarshal([]byte(hwRaw), &hw)
		item.Hardware, item.MemoryGB = redactHardware(hw, dq.IncludeOrg)
		if dq.IncludeOrg {
			switch {
			case !hasBinding:
				item.BindingStatus = "unbound"
			case item.UserID == "":
				item.BindingStatus = "unmatched"
			case item.UserStatus == "inactive":
				item.BindingStatus = "inactive"
			default:
				item.BindingStatus = "bound"
			}
		}
		page.Items = append(page.Items, item)
	}
	return page, rows.Err()
}
