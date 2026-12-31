// Package org manages the organization directory, effective-dated department
// history, trusted SSO installation bindings, and opt-in department usage.
package org

import (
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/linlay/error-hub-server/internal/platform"
)

const (
	MaxImportRows  = 20_000
	MaxImportBytes = 2 << 20
	DefaultIssuer  = "default"
)

var (
	ErrImportInvalid = errors.New("organization import validation failed")
	ErrUserInactive  = errors.New("organization user inactive")
	IDPattern        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

type ImportError struct {
	Kind    string `json:"kind"`
	Line    int    `json:"line"`
	Field   string `json:"field"`
	Message string `json:"message"`
}

type ImportSummary struct {
	DepartmentsAdded     int `json:"departmentsAdded"`
	DepartmentsUpdated   int `json:"departmentsUpdated"`
	DepartmentsUnchanged int `json:"departmentsUnchanged"`
	UsersAdded           int `json:"usersAdded"`
	UsersUpdated         int `json:"usersUpdated"`
	UsersTransferred     int `json:"usersTransferred"`
	UsersDeactivated     int `json:"usersDeactivated"`
	UsersReactivated     int `json:"usersReactivated"`
	UsersUnchanged       int `json:"usersUnchanged"`
}

type ImportResult struct {
	Mode      string        `json:"mode"`
	Valid     bool          `json:"valid"`
	Committed bool          `json:"committed"`
	Error     string        `json:"error,omitempty"`
	Summary   ImportSummary `json:"summary"`
	Errors    []ImportError `json:"errors"`
}

type deptRow struct {
	line     int
	id       string
	parentID string
	name     string
}

type userRow struct {
	line         int
	id           string
	name         string
	departmentID string
	ssoIssuer    string
	ssoSubject   string
	status       string
}

func validName(s string) bool {
	return s != "" && utf8.RuneCountInString(s) <= 64 && strings.IndexFunc(s, unicode.IsControl) < 0
}

func validClaim(s string) bool {
	return len(s) > 0 && len(s) <= 256 && strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0
}

func stripBOM(s string) string {
	return strings.TrimPrefix(s, "\uFEFF")
}

func normalizeHeader(s string) string {
	s = strings.ToLower(strings.TrimSpace(stripBOM(s)))
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "_", "")
	s = strings.ReplaceAll(s, "-", "")
	return s
}

func parseCSVRecords(raw string) ([][]string, error) {
	if !utf8.ValidString(raw) {
		return nil, platform.ErrInvalidJSON
	}
	raw = stripBOM(raw)
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	r := csv.NewReader(strings.NewReader(raw))
	r.FieldsPerRecord = -1
	var out [][]string
	for {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, platform.ErrInvalidJSON
		}
		if len(out) >= MaxImportRows+1 {
			return nil, platform.ErrInvalidJSON
		}
		out = append(out, rec)
	}
	return out, nil
}

func isBlankRow(rec []string) bool {
	for _, cell := range rec {
		if strings.TrimSpace(cell) != "" {
			return false
		}
	}
	return true
}

func parseDepartmentsCSV(raw string) ([]deptRow, []ImportError, error) {
	records, err := parseCSVRecords(raw)
	if err != nil {
		return nil, nil, err
	}
	if len(records) == 0 {
		return nil, nil, nil
	}
	header := records[0]
	idCol, parentCol, nameCol := -1, -1, -1
	for i, h := range header {
		switch normalizeHeader(h) {
		case "departmentid", "deptid", "id", "部门编号", "部门id":
			idCol = i
		case "parentid", "parentdepartmentid", "上级部门编号", "上级部门id":
			parentCol = i
		case "name", "departmentname", "部门名称":
			nameCol = i
		}
	}
	if idCol < 0 || parentCol < 0 || nameCol < 0 {
		return nil, []ImportError{{
			Kind: "department", Line: 1, Field: "header",
			Message: "Expected columns: department_id, parent_id, name",
		}}, nil
	}
	var rows []deptRow
	var errs []ImportError
	seen := map[string]int{}
	for idx, rec := range records[1:] {
		line := idx + 2
		if isBlankRow(rec) {
			continue
		}
		cell := func(c int) string {
			if c >= len(rec) {
				return ""
			}
			return strings.TrimSpace(rec[c])
		}
		id := cell(idCol)
		parent := cell(parentCol)
		name := cell(nameCol)
		rowValid := true
		if !IDPattern.MatchString(id) {
			errs = append(errs, ImportError{Kind: "department", Line: line, Field: "department_id", Message: "Invalid department ID"})
			rowValid = false
		} else if prev, dup := seen[id]; dup {
			errs = append(errs, ImportError{Kind: "department", Line: line, Field: "department_id", Message: fmt.Sprintf("Duplicate department ID (first seen on line %d)", prev)})
			rowValid = false
		} else {
			seen[id] = line
		}
		if parent != "" && !IDPattern.MatchString(parent) {
			errs = append(errs, ImportError{Kind: "department", Line: line, Field: "parent_id", Message: "Invalid parent department ID"})
			rowValid = false
		}
		if parent != "" && parent == id {
			errs = append(errs, ImportError{Kind: "department", Line: line, Field: "parent_id", Message: "Department cannot be its own parent"})
			rowValid = false
		}
		if !validName(name) {
			errs = append(errs, ImportError{Kind: "department", Line: line, Field: "name", Message: "Invalid department name"})
			rowValid = false
		}
		if rowValid {
			rows = append(rows, deptRow{line: line, id: id, parentID: parent, name: name})
		}
	}
	return rows, errs, nil
}

func parseUsersCSV(raw, defaultIssuer string) ([]userRow, []ImportError, error) {
	records, err := parseCSVRecords(raw)
	if err != nil {
		return nil, nil, err
	}
	if len(records) == 0 {
		return nil, nil, nil
	}
	if defaultIssuer == "" {
		defaultIssuer = DefaultIssuer
	}
	header := records[0]
	idCol, nameCol, deptCol, subjectCol, issuerCol, statusCol := -1, -1, -1, -1, -1, -1
	for i, h := range header {
		switch normalizeHeader(h) {
		case "userid", "id", "用户编号", "员工编号":
			idCol = i
		case "name", "username", "姓名":
			nameCol = i
		case "departmentid", "deptid", "部门编号", "部门id":
			deptCol = i
		case "ssosubject", "subject", "sso主体", "账号":
			subjectCol = i
		case "ssoissuer", "issuer", "sso签发者", "签发者":
			issuerCol = i
		case "status", "状态":
			statusCol = i
		}
	}
	if idCol < 0 || nameCol < 0 || deptCol < 0 || subjectCol < 0 || statusCol < 0 {
		return nil, []ImportError{{
			Kind: "user", Line: 1, Field: "header",
			Message: "Expected columns: user_id, name, department_id, sso_subject, status",
		}}, nil
	}
	var rows []userRow
	var errs []ImportError
	seenID := map[string]int{}
	seenSSO := map[string]int{}
	for idx, rec := range records[1:] {
		line := idx + 2
		if isBlankRow(rec) {
			continue
		}
		cell := func(c int) string {
			if c < 0 || c >= len(rec) {
				return ""
			}
			return strings.TrimSpace(rec[c])
		}
		id := cell(idCol)
		name := cell(nameCol)
		deptID := cell(deptCol)
		subject := cell(subjectCol)
		issuer := cell(issuerCol)
		if issuer == "" {
			issuer = defaultIssuer
		}
		status := strings.ToLower(cell(statusCol))
		rowValid := true
		if !IDPattern.MatchString(id) {
			errs = append(errs, ImportError{Kind: "user", Line: line, Field: "user_id", Message: "Invalid user ID"})
			rowValid = false
		} else if prev, dup := seenID[id]; dup {
			errs = append(errs, ImportError{Kind: "user", Line: line, Field: "user_id", Message: fmt.Sprintf("Duplicate user ID (first seen on line %d)", prev)})
			rowValid = false
		} else {
			seenID[id] = line
		}
		if !validName(name) {
			errs = append(errs, ImportError{Kind: "user", Line: line, Field: "name", Message: "Invalid user name"})
			rowValid = false
		}
		if !IDPattern.MatchString(deptID) {
			errs = append(errs, ImportError{Kind: "user", Line: line, Field: "department_id", Message: "Invalid department ID"})
			rowValid = false
		}
		if !validClaim(issuer) {
			errs = append(errs, ImportError{Kind: "user", Line: line, Field: "sso_issuer", Message: "Invalid SSO issuer"})
			rowValid = false
		}
		if !validClaim(subject) {
			errs = append(errs, ImportError{Kind: "user", Line: line, Field: "sso_subject", Message: "Invalid SSO subject"})
			rowValid = false
		} else if validClaim(issuer) {
			key := issuer + "\x00" + subject
			if prev, dup := seenSSO[key]; dup {
				errs = append(errs, ImportError{Kind: "user", Line: line, Field: "sso_subject", Message: fmt.Sprintf("Duplicate SSO identity (first seen on line %d)", prev)})
				rowValid = false
			} else {
				seenSSO[key] = line
			}
		}
		if status != "active" && status != "inactive" {
			errs = append(errs, ImportError{Kind: "user", Line: line, Field: "status", Message: "Status must be active or inactive"})
			rowValid = false
		}
		if rowValid {
			rows = append(rows, userRow{
				line: line, id: id, name: name, departmentID: deptID,
				ssoIssuer: issuer, ssoSubject: subject, status: status,
			})
		}
	}
	return rows, errs, nil
}

// Import validates and optionally commits department and user CSVs transactionally.
func Import(ctx context.Context, db *sql.DB, actor, defaultIssuer, mode, deptsCSV, usersCSV string, now time.Time) (ImportResult, error) {
	if mode != "preview" && mode != "commit" {
		return ImportResult{}, platform.ErrInvalidJSON
	}
	if len(deptsCSV) > MaxImportBytes || len(usersCSV) > MaxImportBytes {
		return ImportResult{}, platform.ErrInvalidJSON
	}
	if strings.TrimSpace(deptsCSV) == "" && strings.TrimSpace(usersCSV) == "" {
		return ImportResult{}, platform.ErrInvalidJSON
	}

	depts, deptErrs, err := parseDepartmentsCSV(deptsCSV)
	if err != nil {
		return ImportResult{}, err
	}
	users, userErrs, err := parseUsersCSV(usersCSV, defaultIssuer)
	if err != nil {
		return ImportResult{}, err
	}
	res := ImportResult{
		Mode:   mode,
		Errors: append(deptErrs, userErrs...),
	}

	txOpts := &sql.TxOptions{ReadOnly: mode == "preview"}
	tx, err := db.BeginTx(ctx, txOpts)
	if err != nil {
		return ImportResult{}, err
	}
	defer tx.Rollback()

	type existingDept struct{ parentID, name string }
	existingDepts := map[string]existingDept{}
	dRows, err := tx.QueryContext(ctx, "SELECT id,parent_id,name FROM org_department")
	if err != nil {
		return ImportResult{}, err
	}
	for dRows.Next() {
		var id, parent, name string
		if err = dRows.Scan(&id, &parent, &name); err != nil {
			dRows.Close()
			return ImportResult{}, err
		}
		existingDepts[id] = existingDept{parentID: parent, name: name}
	}
	if err = dRows.Err(); err != nil {
		dRows.Close()
		return ImportResult{}, err
	}
	dRows.Close()

	// Build merged department graph to validate parents and cycles.
	mergedDepts := make(map[string]existingDept, len(existingDepts)+len(depts))
	for k, v := range existingDepts {
		mergedDepts[k] = v
	}
	for _, d := range depts {
		mergedDepts[d.id] = existingDept{parentID: d.parentID, name: d.name}
	}
	for _, d := range depts {
		if d.parentID != "" {
			if _, ok := mergedDepts[d.parentID]; !ok {
				res.Errors = append(res.Errors, ImportError{
					Kind: "department", Line: d.line, Field: "parent_id",
					Message: fmt.Sprintf("Parent department %s does not exist", d.parentID),
				})
				continue
			}
			// Walk ancestor chain to detect cycles.
			visited := map[string]bool{d.id: true}
			cur := d.parentID
			for cur != "" {
				if visited[cur] {
					res.Errors = append(res.Errors, ImportError{
						Kind: "department", Line: d.line, Field: "parent_id",
						Message: "Department hierarchy contains a cycle",
					})
					break
				}
				visited[cur] = true
				next, ok := mergedDepts[cur]
				if !ok {
					break
				}
				cur = next.parentID
			}
		}
		if prev, exists := existingDepts[d.id]; !exists {
			res.Summary.DepartmentsAdded++
		} else if prev.parentID != d.parentID || prev.name != d.name {
			res.Summary.DepartmentsUpdated++
		} else {
			res.Summary.DepartmentsUnchanged++
		}
	}

	type existingUser struct{ name, deptID, issuer, subject, status string }
	sameIdentity := func(prev existingUser, u userRow) bool {
		return prev.name == u.name && prev.issuer == u.ssoIssuer && prev.subject == u.ssoSubject && prev.status == u.status
	}
	existingUsers := map[string]existingUser{}
	ssoOwner := map[string]string{}
	uRows, err := tx.QueryContext(ctx, "SELECT id,name,department_id,sso_issuer,sso_subject,status FROM org_user")
	if err != nil {
		return ImportResult{}, err
	}
	for uRows.Next() {
		var id string
		var u existingUser
		if err = uRows.Scan(&id, &u.name, &u.deptID, &u.issuer, &u.subject, &u.status); err != nil {
			uRows.Close()
			return ImportResult{}, err
		}
		existingUsers[id] = u
		ssoOwner[u.issuer+"\x00"+u.subject] = id
	}
	if err = uRows.Err(); err != nil {
		uRows.Close()
		return ImportResult{}, err
	}
	uRows.Close()

	// Account for users in the CSV releasing their old SSO keys when updated.
	nextSSOOwner := make(map[string]string, len(ssoOwner))
	for k, v := range ssoOwner {
		nextSSOOwner[k] = v
	}
	for _, u := range users {
		if prev, exists := existingUsers[u.id]; exists {
			delete(nextSSOOwner, prev.issuer+"\x00"+prev.subject)
		}
	}

	// Even closed bindings are joined to today's directory by SSO key.
	// Restore the original owner after releases. An empty owner reserves an orphaned key.
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT sso_issuer,sso_subject FROM installation_binding WHERE source IN ('staffno','id_token')`)
	if err != nil {
		return ImportResult{}, err
	}
	for rows.Next() {
		var issuer, subject string
		if err = rows.Scan(&issuer, &subject); err != nil {
			rows.Close()
			return ImportResult{}, err
		}
		key := issuer + "\x00" + subject
		nextSSOOwner[key] = ssoOwner[key]
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return ImportResult{}, err
	}

	for _, u := range users {
		if _, ok := mergedDepts[u.departmentID]; !ok {
			res.Errors = append(res.Errors, ImportError{
				Kind: "user", Line: u.line, Field: "department_id",
				Message: fmt.Sprintf("Department %s does not exist", u.departmentID),
			})
		}
		key := u.ssoIssuer + "\x00" + u.ssoSubject
		if owner, taken := nextSSOOwner[key]; taken && owner != u.id {
			res.Errors = append(res.Errors, ImportError{
				Kind: "user", Line: u.line, Field: "sso_subject",
				Message: "SSO identity is already assigned or reserved by device binding history",
			})
		} else {
			nextSSOOwner[key] = u.id
		}
		prev, exists := existingUsers[u.id]
		if !exists {
			res.Summary.UsersAdded++
		} else if sameIdentity(prev, u) && prev.deptID == u.departmentID {
			res.Summary.UsersUnchanged++
		} else {
			res.Summary.UsersUpdated++
			if prev.deptID != u.departmentID {
				res.Summary.UsersTransferred++
			}
			if prev.status == "active" && u.status == "inactive" {
				res.Summary.UsersDeactivated++
			}
			if prev.status == "inactive" && u.status == "active" {
				res.Summary.UsersReactivated++
			}
		}
	}

	if res.Errors == nil {
		res.Errors = []ImportError{}
	}
	res.Valid = len(res.Errors) == 0
	if !res.Valid && mode == "commit" {
		res.Error = "Organization import validation failed"
	}
	if mode == "preview" || !res.Valid {
		return res, nil
	}

	stamp := now.UTC().UnixMilli()
	for _, d := range depts {
		if _, err = tx.ExecContext(ctx, `INSERT INTO org_department(id,parent_id,name,updated_at) VALUES(?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET parent_id=excluded.parent_id,name=excluded.name,updated_at=excluded.updated_at`,
			d.id, d.parentID, d.name, stamp); err != nil {
			return ImportResult{}, err
		}
	}

	// Avoid transient UNIQUE(sso_issuer, sso_subject) conflict when swapping subjects across users.
	for _, u := range users {
		if prev, exists := existingUsers[u.id]; exists && (prev.issuer != u.ssoIssuer || prev.subject != u.ssoSubject) {
			if _, err = tx.ExecContext(ctx, "UPDATE org_user SET sso_issuer=?,sso_subject=? WHERE id=?", "__tmp__", "__tmp__"+u.id, u.id); err != nil {
				return ImportResult{}, err
			}
		}
	}

	for _, u := range users {
		prev, exists := existingUsers[u.id]
		if exists && sameIdentity(prev, u) {
			if prev.deptID == u.departmentID {
				continue
			}
			if _, err = tx.ExecContext(ctx, "UPDATE org_user SET department_id=? WHERE id=?", u.departmentID, u.id); err != nil {
				return ImportResult{}, err
			}
		} else if _, err = tx.ExecContext(ctx, `INSERT INTO org_user(id,name,department_id,sso_issuer,sso_subject,status,updated_at) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET name=excluded.name,department_id=excluded.department_id,sso_issuer=excluded.sso_issuer,sso_subject=excluded.sso_subject,status=excluded.status,updated_at=excluded.updated_at`,
			u.id, u.name, u.departmentID, u.ssoIssuer, u.ssoSubject, u.status, stamp); err != nil {
			return ImportResult{}, err
		}
		if !exists {
			if _, err = tx.ExecContext(ctx, `INSERT INTO org_user_history(user_id,department_id,status,effective_from,effective_to) VALUES(?,?,?,?,NULL)`,
				u.id, u.departmentID, u.status, stamp); err != nil {
				return ImportResult{}, err
			}
		} else if prev.deptID != u.departmentID || prev.status != u.status {
			if _, err = tx.ExecContext(ctx, `UPDATE org_user_history SET effective_to=? WHERE user_id=? AND effective_to IS NULL`, stamp, u.id); err != nil {
				return ImportResult{}, err
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO org_user_history(user_id,department_id,status,effective_from,effective_to) VALUES(?,?,?,?,NULL)`,
				u.id, u.departmentID, u.status, stamp); err != nil {
				return ImportResult{}, err
			}
		}
		if u.status == "inactive" {
			if _, err = tx.ExecContext(ctx, `UPDATE installation_binding SET unbound_at=? WHERE sso_issuer=? AND sso_subject=? AND unbound_at IS NULL`,
				stamp, u.ssoIssuer, u.ssoSubject); err != nil {
				return ImportResult{}, err
			}
		}
	}

	detail := fmt.Sprintf("depts:+%d/~%d users:+%d/~%d/transfer:%d/inactive:%d",
		res.Summary.DepartmentsAdded, res.Summary.DepartmentsUpdated,
		res.Summary.UsersAdded, res.Summary.UsersUpdated,
		res.Summary.UsersTransferred, res.Summary.UsersDeactivated)
	if err = platform.Audit(tx, actor, "org.import", "organization", "roster", detail); err != nil {
		return ImportResult{}, err
	}
	if err = tx.Commit(); err != nil {
		return ImportResult{}, err
	}
	res.Committed = true
	return res, nil
}
