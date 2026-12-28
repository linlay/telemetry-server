package rollout

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/linlay/error-hub-server/internal/platform"
)

var (
	ErrSigning  = errors.New("rollout signing is disabled")
	ErrConflict = errors.New("rollout draft or snapshot changed")
	ErrSnapshot = errors.New("cannot verify rollout snapshot with the configured key")
)

type Entry struct {
	Version  int    `json:"version"`
	At       int64  `json:"at"`
	Actor    string `json:"actor"`
	Restored int    `json:"restoredFrom"`
}
type Snapshot struct {
	Project string `json:"projectId"`
	Entry
	Draft
}
type Status struct {
	Draft
	Current   *Snapshot `json:"current"`
	History   []Entry   `json:"history"`
	PublicKey []byte    `json:"publicKey"`
	Revision  string    `json:"revision"`
}
type JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	Kid string `json:"kid"`
	X   string `json:"x"`
}

func publicJWK(pub ed25519.PublicKey) JWK {
	return JWK{"OKP", "Ed25519", fmt.Sprintf("%x", sha256.Sum256(pub)), base64.RawURLEncoding.EncodeToString(pub)}
}

type Manager struct {
	jwk     *JWK
	archive map[string]ed25519.PublicKey
	key     ed25519.PrivateKey
	pub     ed25519.PublicKey
	changes sync.Mutex
	latest  sync.Map // project ID -> immutable *Snapshot
}

func (m *Manager) JWK() *JWK { return m.jwk }

func (m *Manager) loadArchive(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if platform.ExactObject(data, "keys", &set) != nil || set.Keys == nil {
		return errors.New("invalid signing archive JWKS")
	}
	m.archive = make(map[string]ed25519.PublicKey)
	for _, raw := range set.Keys {
		var j JWK
		if platform.ExactObject(raw, "kty crv kid x", &j) != nil {
			return errors.New("invalid signing archive entry")
		}
		pub, err := base64.RawURLEncoding.DecodeString(j.X)
		if err != nil || len(pub) != ed25519.PublicKeySize || publicJWK(pub) != j || m.archive[j.Kid] != nil {
			return errors.New("invalid or duplicate signing archive key")
		}
		m.archive[j.Kid] = pub
	}
	delete(m.archive, m.jwk.Kid)
	return nil
}

func New(path, archive string, db *sql.DB) (*Manager, error) {
	m := &Manager{}
	if path == "" {
		return m, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("cannot read TELEMETRY_SIGNING_KEY")
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" || len(rest) > 0 {
		return nil, errors.New("expected a single PKCS8 PEM signing key")
	}
	raw, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, ok := raw.(ed25519.PrivateKey)
	if err != nil || !ok {
		return nil, errors.New("expected an Ed25519 signing key")
	}
	m.key = key
	m.pub = key.Public().(ed25519.PublicKey)
	jwk := publicJWK(m.pub)
	m.jwk = &jwk
	if archive != "" {
		if err := m.loadArchive(archive); err != nil {
			return nil, err
		}
	}
	rows, err := db.Query("SELECT project_id,version,payload,signature FROM rollout_snapshot WHERE (project_id,version) IN (SELECT project_id,max(version) FROM rollout_snapshot GROUP BY project_id)")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var project string
		var version int
		var payload, sig []byte
		if err := rows.Scan(&project, &version, &payload, &sig); err != nil {
			return nil, err
		}
		s, err := m.verified(project, version, payload, sig)
		if err != nil {
			return nil, err
		}
		m.latest.Store(project, s)
	}
	return m, rows.Err()
}

func (m *Manager) verified(project string, version int, payload, sig []byte) (*Snapshot, error) {
	var s Snapshot
	valid := ed25519.Verify(m.pub, payload, sig)
	if !valid {
		for _, pub := range m.archive {
			if ed25519.Verify(pub, payload, sig) {
				valid = true
				break
			}
		}
	}
	if !valid || json.Unmarshal(payload, &s) != nil || s.Project != project || s.Version != version {
		return nil, ErrSnapshot
	}
	return &s, nil
}

func (m *Manager) current(project string) *Snapshot {
	v, _ := m.latest.Load(project)
	s, _ := v.(*Snapshot)
	return s
}
func (m *Manager) Active(project string) int {
	n := 0
	if s := m.current(project); s != nil {
		for _, f := range s.Flags {
			if f.Enabled {
				for _, r := range f.Rules {
					if r.Percent > 0 {
						n++
						break
					}
				}
			}
		}
	}
	return n
}

type Decision struct {
	Kid         string `json:"kid"`
	Project     string `json:"projectId"`
	Version     int    `json:"snapshotVersion"`
	At          int64  `json:"evaluatedAt"`
	Expires     int64  `json:"expiresAt"`
	RequestHash string `json:"requestHash"`
	Result
}
type Signed struct {
	Decision
	Payload   []byte `json:"signedPayload"`
	Signature []byte `json:"signature"`
}

// Sign the exact returned decision, including the caller's project alias and
// a binding to this installation and raw request. No database access here.
func (m *Manager) Serve(project, alias, device, subject string, c Context, body []byte, now time.Time) (Signed, error) {
	if m.key == nil {
		return Signed{}, ErrSigning
	}
	s := m.current(project)
	if s == nil {
		return Signed{}, sql.ErrNoRows
	}
	sum := sha256.Sum256([]byte(device + "\x00" + string(body)))
	d := Decision{m.jwk.Kid, alias, s.Version, now.UnixMilli(), now.Add(15 * time.Minute).UnixMilli(), hex.EncodeToString(sum[:]), s.Evaluate(project, device, subject, c)}
	payload, err := json.Marshal(d)
	if err != nil {
		return Signed{}, err
	}
	return Signed{d, payload, ed25519.Sign(m.key, payload)}, nil
}

func readItems[T any](tx *sql.Tx, query, project string) ([]T, error) {
	rows, err := tx.Query(query, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []T{}
	for rows.Next() {
		var data []byte
		if err = rows.Scan(&data); err != nil {
			return nil, err
		}
		var v T
		if err = json.Unmarshal(data, &v); err != nil {
			return nil, err
		}
		list = append(list, v)
	}
	return list, rows.Err()
}
func draft(tx *sql.Tx, project string) (Draft, error) {
	flags, err := readItems[Flag](tx, "SELECT body FROM rollout_flag WHERE project_id=? ORDER BY key", project)
	if err != nil {
		return Draft{}, err
	}
	channels, err := readItems[Channel](tx, "SELECT body FROM rollout_channel WHERE project_id=? ORDER BY key", project)
	return Draft{flags, channels}, err
}
func revision(d Draft, version int) string {
	b, _ := json.Marshal(d)
	return fmt.Sprintf("%d-%x", version, sha256.Sum256(b))
}
func (m *Manager) Status(ctx context.Context, db *sql.DB, project string) (Status, error) {
	m.changes.Lock()
	defer m.changes.Unlock()
	s := Status{PublicKey: m.pub, Current: m.current(project), History: []Entry{}}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return s, err
	}
	defer tx.Rollback()
	if s.Draft, err = draft(tx, project); err != nil {
		return s, err
	}
	rows, err := tx.Query("SELECT version,created_at,actor,restored_from FROM rollout_snapshot WHERE project_id=? ORDER BY version DESC", project)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var v Entry
		if err = rows.Scan(&v.Version, &v.At, &v.Actor, &v.Restored); err != nil {
			return s, err
		}
		s.History = append(s.History, v)
	}
	s.Revision = revision(s.Draft, latestVersion(s.History))
	return s, rows.Err()
}
func latestVersion(history []Entry) int {
	if len(history) > 0 {
		return history[0].Version
	}
	return 0
}

// A publication checks the revision previewed by the administrator. A rollback
// creates a new version from the preceding signed snapshot, keeping drafts intact.
func (m *Manager) Publish(ctx context.Context, db *sql.DB, project, actor, expected string, rollback bool) (Entry, error) {
	if m.key == nil {
		return Entry{}, ErrSigning
	}
	m.changes.Lock()
	defer m.changes.Unlock()
	var entry Entry
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return entry, err
	}
	defer tx.Rollback()
	d, err := draft(tx, project)
	if err != nil {
		return entry, err
	}
	current := 0
	if s := m.current(project); s != nil {
		current = s.Version
	}
	if revision(d, current) != expected {
		return entry, ErrConflict
	}
	entry = Entry{Version: current + 1, At: time.Now().UnixMilli(), Actor: actor}
	action := "rollout.publish"
	if rollback {
		action = "rollout.rollback"
		entry.Restored = current - 1
		var body, sig []byte
		err = tx.QueryRow("SELECT payload,signature FROM rollout_snapshot WHERE project_id=? AND version=?", project, entry.Restored).Scan(&body, &sig)
		if err != nil {
			return entry, err
		}
		s, err := m.verified(project, entry.Restored, body, sig)
		if err != nil {
			return entry, err
		}
		d = s.Draft
	}
	snapshot := &Snapshot{Project: project, Entry: entry, Draft: d}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return entry, err
	}
	if len(data) > 256<<10 {
		return entry, platform.ErrInvalidJSON
	}
	_, err = tx.Exec("INSERT INTO rollout_snapshot(project_id,version,created_at,actor,restored_from,payload,signature) VALUES(?,?,?,?,?,?,?)", project, entry.Version, entry.At, actor, entry.Restored, data, ed25519.Sign(m.key, data))
	if err != nil {
		return entry, err
	}
	if _, err = tx.Exec("DELETE FROM rollout_snapshot WHERE project_id=? AND version<=?", project, entry.Version-50); err != nil {
		return entry, err
	}
	if err = platform.Audit(tx, actor, action, "project", project, fmt.Sprintf("v%d", entry.Version)); err != nil {
		return entry, err
	}
	if err = tx.Commit(); err != nil {
		return entry, err
	}
	m.latest.Store(project, snapshot)
	return entry, nil
}

func (m *Manager) Edit(ctx context.Context, db *sql.DB, project, actor, kind, key, expected string, body json.RawMessage) error {
	var table string
	switch kind {
	case "flags":
		table = "rollout_flag"
		var f Flag
		if !flagKey.MatchString(key) || body != nil && (json.Unmarshal(body, &f) != nil || f.Key != key) {
			return platform.ErrInvalidJSON
		}
		if body != nil {
			body, _ = json.Marshal(f)
		}
	case "channels":
		table = "rollout_channel"
		var ch Channel
		if !validChannel(key) || body != nil && (json.Unmarshal(body, &ch) != nil || ch.Channel != key) {
			return platform.ErrInvalidJSON
		}
		if body != nil {
			body, _ = json.Marshal(ch)
		}
	default:
		return platform.ErrInvalidJSON
	}
	m.changes.Lock()
	defer m.changes.Unlock()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	d, err := draft(tx, project)
	if err != nil {
		return err
	}
	var current int
	if err = tx.QueryRow("SELECT coalesce(max(version),0) FROM rollout_snapshot WHERE project_id=?", project).Scan(&current); err != nil {
		return err
	}
	if revision(d, current) != expected {
		return ErrConflict
	}
	action := "rollout.save"
	if body == nil {
		action = "rollout.delete"
		res, err := tx.Exec("DELETE FROM "+table+" WHERE project_id=? AND key=?", project, key)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return sql.ErrNoRows
		}
	} else {
		if _, err = tx.Exec("INSERT INTO "+table+"(project_id,key,body) VALUES(?,?,?) ON CONFLICT(project_id,key) DO UPDATE SET body=excluded.body", project, key, string(body)); err != nil {
			return err
		}
		updated, err := draft(tx, project)
		if err != nil {
			return err
		}
		data, _ := json.Marshal(updated)
		if len(updated.Flags) > 100 || len(data) > 250<<10 {
			return platform.ErrInvalidJSON
		}
	}
	if err = platform.Audit(tx, actor, action, table, project, key); err != nil {
		return err
	}
	return tx.Commit()
}

func (m *Manager) PublicKey() []byte { return append([]byte(nil), m.pub...) }
