// Package feedback handles user-initiated text reports and optional snapshots.
package feedback

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/linlay/error-hub-server/internal/modules/profile"
	"github.com/linlay/error-hub-server/internal/platform"
)

var (
	categories  = []string{"bug", "feature", "experience", "performance", "other"}
	statuses    = []string{"open", "triaged", "planned", "resolved", "closed"}
	ErrConflict = errors.New("feedback ID already used")
)

const MaxReports = 10000

type Snapshot struct {
	profile.Snapshot
	Events []string `json:"eventIds,omitempty"`
}

type Report struct {
	ID          string    `json:"feedbackId"`
	Category    string    `json:"category"`
	Content     string    `json:"content"`
	Contact     string    `json:"contact,omitempty"`
	Context     *Snapshot `json:"context,omitempty"`
	RequireAuth bool      `json:"requireAuth,omitempty"`
}

func (s *Snapshot) UnmarshalJSON(raw []byte) error {
	var wire struct {
		Mode                         string `json:"deploymentMode"`
		Version, OS, OSVersion, Arch string
		Hardware                     profile.Hardware
		EventIDs                     []string
	}
	if platform.ExactObject(raw, "deploymentMode version os osVersion arch hardware eventIds", &wire) != nil || len(wire.EventIDs) > 5 {
		return platform.ErrInvalidJSON
	}
	for i, id := range wire.EventIDs {
		if !profile.ValidID.MatchString(id) || slices.Contains(wire.EventIDs[:i], id) {
			return platform.ErrInvalidJSON
		}
	}
	s.Snapshot = profile.Snapshot{Mode: wire.Mode, Version: wire.Version, OS: wire.OS, OSVersion: wire.OSVersion, Arch: wire.Arch, Hardware: wire.Hardware}
	if !s.Valid() {
		return platform.ErrInvalidJSON
	}
	s.Events = wire.EventIDs
	return nil
}

func Parse(raw []byte) (Report, error) {
	var r Report
	if platform.ExactObject(raw, "feedbackId category content contact context requireAuth", &r) != nil ||
		!profile.ValidID.MatchString(r.ID) || !slices.Contains(categories, r.Category) || len(r.Content) > 4096 ||
		strings.TrimSpace(r.Content) == "" || strings.ContainsRune(r.Content, 0) ||
		utf8.RuneCountInString(r.Contact) > 128 || strings.IndexFunc(r.Contact, unicode.IsControl) >= 0 {
		return Report{}, platform.ErrInvalidJSON
	}
	r.Content = strings.TrimSpace(r.Content)
	r.Contact = strings.TrimSpace(r.Contact)
	return r, nil
}

type Identity struct {
	Issuer  string `json:"issuer,omitempty"`
	Subject string `json:"subject,omitempty"`
	Name    string `json:"name,omitempty"`
}

func Submit(ctx context.Context, db *sql.DB, project string, r Report, account Identity, now time.Time) error {
	var snapshot sql.NullString
	if r.Context != nil {
		encoded, err := json.Marshal(r.Context)
		if err != nil {
			return err
		}
		snapshot = sql.NullString{String: string(encoded), Valid: true}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var same bool
	err = tx.QueryRow(`SELECT category=? AND content=? AND contact=? AND context IS ? AND account_issuer=? AND account_subject=?
 FROM feedback WHERE project_id=? AND id=?`, r.Category, r.Content, r.Contact, snapshot, account.Issuer, account.Subject, project, r.ID).Scan(&same)
	if err == nil {
		if !same {
			return ErrConflict
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var count int
	if err = tx.QueryRow("SELECT count(*) FROM feedback").Scan(&count); err != nil {
		return err
	}
	if count >= MaxReports {
		return profile.ErrCapacity
	}
	_, err = tx.Exec(`INSERT INTO feedback(project_id,id,created_at,category,content,contact,context,account_issuer,account_subject,account_name)
 VALUES(?,?,?,?,?,?,?,?,?,?)`, project, r.ID, now.UnixMilli(), r.Category, r.Content, r.Contact, snapshot, account.Issuer, account.Subject, account.Name)
	if err != nil {
		return err
	}
	return tx.Commit()
}

type Item struct {
	ID       string `json:"feedbackId"`
	Created  int64  `json:"createdAt"`
	Category string `json:"category"`
	Status   string `json:"status"`
	Content  string `json:"content"`
	Version  string `json:"version,omitempty"`
	OS       string `json:"os,omitempty"`
}
type PendingBucket struct {
	Category string `json:"category"`
	Age      int    `json:"age"`
	Count    int    `json:"count"`
}

type Page struct {
	Items   []Item          `json:"items"`
	Total   int             `json:"total"`
	Pending []PendingBucket `json:"pending"`
}

func List(ctx context.Context, db *sql.DB, project string, q url.Values, now time.Time) (Page, error) {
	page := Page{Items: []Item{}, Pending: []PendingBucket{}}
	args := []any{project}
	where := " FROM feedback WHERE project_id=?"
	offset := 0
	var category string
	var age int
	for k, values := range q {
		if len(values) != 1 || len(values[0]) > 64 {
			return page, platform.ErrInvalidJSON
		}
		v := values[0]
		switch k {
		case "pending":
			cat, bucket, ok := strings.Cut(v, ":")
			if !ok || !slices.Contains(categories, cat) || len(bucket) != 1 || bucket[0] < '0' || bucket[0] > '3' ||
				(q.Get("status") != "" && q.Get("status") != "open") || (q.Get("category") != "" && q.Get("category") != cat) {
				return page, platform.ErrInvalidJSON
			}
			category, age = cat, int(bucket[0]-'0')
			continue
		case "account":
			where += " AND (instr(lower(account_subject),lower(?))>0 OR instr(lower(account_name),lower(?))>0)"
			args = append(args, v)
		case "page":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > MaxReports {
				return page, platform.ErrInvalidJSON
			}
			offset = (n - 1) * 20
			continue
		case "status", "category":
			if k == "status" && !slices.Contains(statuses, v) || k == "category" && !slices.Contains(categories, v) {
				return page, platform.ErrInvalidJSON
			}
			where += " AND " + k + "=?"
		case "version", "os", "deploymentMode":
			where += " AND json_extract(context,'$." + k + "')=?"
		default:
			return page, platform.ErrInvalidJSON
		}
		args = append(args, v)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	// Keep the whole matrix visible while drilling into one cell. Use the same
	// instant and half-open intervals for both the matrix and the ticket list.
	const bucketSQL = "CASE WHEN created_at > ? THEN 0 WHEN created_at > ? THEN 1 WHEN created_at > ? THEN 2 ELSE 3 END"
	limits := []any{now.Add(-24 * time.Hour).UnixMilli(), now.Add(-72 * time.Hour).UnixMilli(), now.Add(-168 * time.Hour).UnixMilli()}
	order := " ORDER BY created_at DESC,id"
	if q.Get("status") == "" || q.Get("status") == "open" {
		buckets, err := tx.QueryContext(ctx, "SELECT category,"+bucketSQL+",count(*)"+where+
			" AND status='open' GROUP BY 1,2 ORDER BY 1,2", append(limits, args...)...)
		if err != nil {
			return page, err
		}
		defer buckets.Close()
		for buckets.Next() {
			var b PendingBucket
			if err = buckets.Scan(&b.Category, &b.Age, &b.Count); err != nil {
				return page, err
			}
			page.Pending = append(page.Pending, b)
		}
		if err = buckets.Err(); err != nil {
			return page, err
		}
	}
	if category != "" {
		where += " AND status='open' AND category=? AND " + bucketSQL + "=?"
		args = append(args, category)
		args = append(args, limits...)
		args = append(args, age)
		order = " ORDER BY created_at,id"
	}
	if err = tx.QueryRow("SELECT count(*)"+where, args...).Scan(&page.Total); err != nil {
		return page, err
	}
	rows, err := tx.Query(`SELECT id,created_at,category,status,substr(content,1,120),
 coalesce(json_extract(context,'$.version'),''),coalesce(json_extract(context,'$.os'),'')`+where+order+" LIMIT 20 OFFSET ?", append(args, offset)...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		var item Item
		if err = rows.Scan(&item.ID, &item.Created, &item.Category, &item.Status, &item.Content, &item.Version, &item.OS); err != nil {
			return page, err
		}
		page.Items = append(page.Items, item)
	}
	return page, rows.Err()
}

type Detail struct {
	Report
	Identity
	Created int64  `json:"createdAt"`
	Status  string `json:"status"`
}

func Get(ctx context.Context, db *sql.DB, project, id string) (Detail, error) {
	var d Detail
	var snapshot sql.NullString
	d.ID = id
	err := db.QueryRowContext(ctx, `SELECT created_at,category,status,content,contact,json_remove(context,'$.toolchains'),account_issuer,account_subject,account_name
 FROM feedback WHERE project_id=? AND id=?`, project, id).Scan(&d.Created, &d.Category, &d.Status, &d.Content, &d.Contact, &snapshot, &d.Issuer, &d.Subject, &d.Name)
	if err == nil && snapshot.Valid {
		err = json.Unmarshal([]byte(snapshot.String), &d.Context)
	}
	return d, err
}

type Change struct {
	At       int64  `json:"at"`
	Actor    string `json:"actor"`
	Previous string `json:"previous"`
	Status   string `json:"status"`
}

func History(ctx context.Context, db *sql.DB, project, id string) ([]Change, error) {
	rows, err := db.QueryContext(ctx, "SELECT changed_at,actor,previous,status FROM feedback_history WHERE project_id=? AND feedback_id=? ORDER BY seq DESC", project, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Change{}
	for rows.Next() {
		var c Change
		if err = rows.Scan(&c.At, &c.Actor, &c.Previous, &c.Status); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
func Update(ctx context.Context, db *sql.DB, project, id, actor, status string) error {
	if !slices.Contains(statuses, status) {
		return platform.ErrInvalidJSON
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var old string
	if err = tx.QueryRow("SELECT status FROM feedback WHERE project_id=? AND id=?", project, id).Scan(&old); err != nil {
		return err
	}
	if old == status {
		return nil
	}
	if _, err = tx.Exec("UPDATE feedback SET status=? WHERE project_id=? AND id=?", status, project, id); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO feedback_history(project_id,feedback_id,changed_at,actor,previous,status) VALUES(?,?,?,?,?,?)", project, id, time.Now().UnixMilli(), actor, old, status); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM feedback_history WHERE project_id=? AND feedback_id=? AND seq<=(SELECT seq FROM feedback_history
 WHERE project_id=? AND feedback_id=? ORDER BY seq DESC LIMIT 1 OFFSET 100)`, project, id, project, id); err != nil {
		return err
	}
	if err = platform.Audit(tx, actor, "feedback.status", "feedback", project+"/"+id, old+" → "+status); err != nil {
		return err
	}
	return tx.Commit()
}
