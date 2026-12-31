package notices

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/linlay/error-hub-server/internal/modules/rollout"
	"github.com/linlay/error-hub-server/internal/platform"
)

type item struct {
	ID      int64  `json:"id"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	Starts  int64  `json:"startsAt"`
	Ends    int64  `json:"endsAt"`
	Test    bool   `json:"test"`
	Account bool   `json:"account"`
	Receipt string `json:"receipt"`
}

func Deliver(ctx context.Context, db *sql.DB, key *platform.Signer, project, device, subject string, c rollout.Context, body []byte, now time.Time) (map[string]any, error) {
	rows, err := db.QueryContext(ctx, `SELECT id,content,starts,ends,test FROM notice
 WHERE project_id=? AND published>0 AND revoked=0 AND starts<=? AND ends>?
 ORDER BY starts DESC,published DESC,id DESC`, project, now.UnixMilli(), now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []item
	for rows.Next() {
		var raw []byte
		var n Content
		var v item
		if err = rows.Scan(&v.ID, &raw, &v.Starts, &v.Ends, &v.Test); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &n); err != nil {
			return nil, err
		}
		if n.Scope != "all" {
			if n.Rule == nil || !rollout.Matches(project, device, subject, c, fmt.Sprintf("notice:%d", v.ID), []rollout.Rule{*n.Rule}) {
				continue
			}
			v.Account = len(n.Rule.Subjects) > 0
		}
		if key.JWK() == nil {
			return nil, rollout.ErrSigning
		}
		v.Title, v.Body = n.Title, n.Body
		expiry := now.Add(24 * time.Hour).UnixMilli()
		msg, _ := receiptMessage(project, device, v.ID, expiry)
		v.Receipt = fmt.Sprintf("%d.%s", expiry, base64.RawURLEncoding.EncodeToString(key.Sign(msg)))
		items = append(items, v)
	}
	if err = rows.Err(); err != nil || len(items) == 0 {
		return nil, err
	}
	payload, err := json.Marshal(map[string]any{
		"purpose": "notices", "kid": key.JWK().Kid, "projectId": "desktop", "requestHash": platform.RequestHash(device, body),
		"evaluatedAt": now.UnixMilli(), "expiresAt": now.Add(15 * time.Minute).UnixMilli(), "items": items,
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"kid": key.JWK().Kid, "signedPayload": payload, "signature": key.Sign(payload)}, nil
}

func receiptMessage(project, device string, id, expiry int64) ([]byte, []byte) {
	digest := sha256.Sum256([]byte(project + "\x00" + device))
	return fmt.Appendf(nil, "notice.receipt\x00%s\x00%d\x00%x\x00%d", project, id, digest, expiry), digest[:]
}

func Record(ctx context.Context, db *sql.DB, key *platform.Signer, project, device string, body []byte, now time.Time) error {
	var in struct {
		ID             int64
		Receipt, Event string
	}
	if platform.ExactObject(body, "id receipt event", &in) != nil || in.Event != "shown" && in.Event != "confirmed" {
		return platform.ErrInvalidJSON
	}
	exp, sig, _ := strings.Cut(in.Receipt, ".")
	expiry, err := strconv.ParseInt(exp, 10, 64)
	if err != nil || expiry <= now.UnixMilli() {
		return platform.ErrInvalidJSON
	}
	msg, digest := receiptMessage(project, device, in.ID, expiry)
	signature, err := base64.RawURLEncoding.Strict().DecodeString(sig)
	if err != nil || !key.Verify(msg, signature) {
		return platform.ErrInvalidJSON
	}
	_, err = db.ExecContext(ctx, `INSERT INTO notice_receipt(notice_id,installation,confirmed) VALUES(?,?,?)
 ON CONFLICT(notice_id,installation) DO UPDATE SET confirmed=1 WHERE excluded.confirmed=1 AND confirmed=0`, in.ID, digest, in.Event == "confirmed")
	return err
}
