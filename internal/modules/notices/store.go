// Package notices stores immutable publications and editable drafts.
package notices

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/linlay/error-hub-server/internal/modules/rollout"
	"github.com/linlay/error-hub-server/internal/platform"
)

var (
	ErrCapacity = errors.New("more than 20 simultaneous notices")
	ErrIdentity = errors.New("account verification unavailable")
)

type Content struct {
	Title string        `json:"title"`
	Body  string        `json:"body"`
	Scope string        `json:"scope"`
	Rule  *rollout.Rule `json:"rule,omitempty"`
}
type Notice struct {
	Content
	ID        int64  `json:"id"`
	Revision  int    `json:"revision"`
	Starts    int64  `json:"startsAt"`
	Ends      int64  `json:"endsAt"`
	Published int64  `json:"publishedAt"`
	Actor     string `json:"actor"`
	Test      bool   `json:"test"`
	Revoked   int64  `json:"revokedAt"`
	Shown     int    `json:"shown"`
	Confirmed int    `json:"confirmed"`
}

type Change struct {
	Action     string
	ID         int64
	Revision   int
	Draft      json.RawMessage
	Subject    string
	ConfirmAll bool
}

func (n *Notice) valid(now int64) bool {
	if strings.TrimSpace(n.Title) == "" || utf8.RuneCountInString(n.Title) > 120 ||
		strings.TrimSpace(n.Body) == "" || utf8.RuneCountInString(n.Body) > 4000 ||
		n.Starts < 0 || n.Ends <= max(n.Starts, now) || n.Ends > 8640000000000000 {
		return false
	}
	r := n.Rule
	if n.Scope == "all" {
		return r == nil
	}
	return n.Scope == "targeted" && r != nil && r.Percent > 0 && r.Channel == "" && r.Mode == "" &&
		(r.OS == "" || r.OS == "darwin" || r.OS == "win32") && (r.Subjects == nil || len(r.Subjects) > 0) &&
		(r.Percent < 100 || r.OS != "" || r.Min != "" || r.Max != "" || len(r.Subjects) > 0)
}

// The catalog's single writer serializes the revision, peak and audit checks.
func Save(ctx context.Context, db *sql.DB, project, actor string, in Change, signing, identity bool, now time.Time) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	id, at := in.ID, now.UnixMilli()
	var n Notice
	var raw []byte
	if id != 0 {
		err = tx.QueryRow("SELECT content,starts,ends,published,revoked FROM notice WHERE project_id=? AND id=? AND revision=?", project, id, in.Revision).Scan(&raw, &n.Starts, &n.Ends, &n.Published, &n.Revoked)
		if err == sql.ErrNoRows {
			return rollout.ErrConflict
		}
		if err != nil {
			return err
		}
		if n.Revoked != 0 || (n.Published != 0) != (in.Action == "revoke") {
			return rollout.ErrConflict
		}
		if err = json.Unmarshal(raw, &n.Content); err != nil {
			return err
		}
	} else if in.Action != "save" || in.Revision != 0 {
		return platform.ErrInvalidJSON
	}
	if (in.Action == "save") != (in.Draft != nil) || in.Action != "test" && in.Subject != "" || in.Action != "publish" && in.ConfirmAll {
		return platform.ErrInvalidJSON
	}
	switch in.Action {
	case "save":
		n = Notice{}
		if platform.ExactObject(in.Draft, "title body scope rule startsAt endsAt", &n) != nil || !n.valid(at) {
			return platform.ErrInvalidJSON
		}
		raw, _ = json.Marshal(n.Content)
		if id == 0 {
			err = tx.QueryRow("INSERT INTO notice(project_id,content,starts,ends) VALUES(?,?,?,?) RETURNING id", project, raw, n.Starts, n.Ends).Scan(&id)
		} else {
			_, err = tx.Exec("UPDATE notice SET content=?,starts=?,ends=?,revision=revision+1 WHERE id=?", raw, n.Starts, n.Ends, id)
		}
	case "revoke":
		_, err = tx.Exec("UPDATE notice SET revoked=?,revision=revision+1 WHERE id=?", at, id)
	case "publish", "test":
		if !signing {
			return rollout.ErrSigning
		}
		if in.Action == "test" {
			if !rollout.ValidSubject(in.Subject) {
				return platform.ErrInvalidJSON
			}
			n.Scope, n.Rule = "targeted", &rollout.Rule{Percent: 100, Subjects: []string{in.Subject}}
			n.Starts, n.Ends = at, now.Add(15*time.Minute).UnixMilli()
			raw, _ = json.Marshal(n.Content)
		} else if (n.Scope == "all") != in.ConfirmAll || !n.valid(at) {
			return platform.ErrInvalidJSON
		}
		if n.Rule != nil && len(n.Rule.Subjects) > 0 && !identity {
			return ErrIdentity
		}
		n.Starts = max(n.Starts, at)
		if err = checkOverlap(tx, project, n.Starts, n.Ends); err != nil {
			return err
		}
		if in.Action == "test" {
			err = tx.QueryRow("INSERT INTO notice(project_id,content,starts,ends,published,actor,test) VALUES(?,?,?,?,?,?,1) RETURNING id", project, raw, n.Starts, n.Ends, at, actor).Scan(&id)
		} else {
			_, err = tx.Exec("UPDATE notice SET starts=?,published=?,actor=?,revision=revision+1 WHERE id=?", n.Starts, at, actor, id)
		}
	default:
		return platform.ErrInvalidJSON
	}
	if err != nil {
		return err
	}
	if err = platform.Audit(tx, actor, "notice."+in.Action, "project", project, fmt.Sprintf("#%d", id)); err != nil {
		return err
	}
	return tx.Commit()
}

// Group simultaneous starts and ends before computing the peak on [start,end).
func checkOverlap(tx *sql.Tx, project string, start, end int64) error {
	var peak int
	err := tx.QueryRow(`WITH overlaps AS (
 SELECT starts,ends FROM notice WHERE project_id=? AND published>0 AND revoked=0 AND ends>? AND starts<?),
 events(t,delta) AS (SELECT starts,1 FROM overlaps UNION ALL SELECT ends,-1 FROM overlaps)
 SELECT coalesce(max(active),0) FROM (SELECT sum(sum(delta)) OVER(ORDER BY t) AS active FROM events GROUP BY t)`, project, start, end).Scan(&peak)
	if err == nil && peak >= 20 {
		return ErrCapacity
	}
	return err
}

func List(ctx context.Context, db *sql.DB, project string, before int64) ([]Notice, error) {
	rows, err := db.QueryContext(ctx, `WITH page AS (SELECT * FROM notice WHERE project_id=? AND id<? ORDER BY id DESC LIMIT 51)
 SELECT p.id,p.revision,p.content,p.starts,p.ends,p.published,p.actor,p.test,p.revoked,
 p.shown+count(r.installation),p.confirmed+coalesce(sum(r.confirmed),0)
 FROM page p LEFT JOIN notice_receipt r ON p.id=r.notice_id GROUP BY p.id ORDER BY p.id DESC`, project, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Notice{}
	for rows.Next() {
		var n Notice
		var raw []byte
		if err = rows.Scan(&n.ID, &n.Revision, &raw, &n.Starts, &n.Ends, &n.Published, &n.Actor, &n.Test, &n.Revoked, &n.Shown, &n.Confirmed); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &n.Content); err != nil {
			return nil, err
		}
		items = append(items, n)
	}
	return items, rows.Err()
}
