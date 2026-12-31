package org

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"time"

	"github.com/linlay/error-hub-server/internal/platform"
)

type BindOutcome struct {
	Bound   bool   `json:"bound"`
	Matched bool   `json:"matched"`
	UserID  string `json:"userId,omitempty"`
}

func DeviceDigest(project, deviceID string) []byte {
	v := sha256.Sum256([]byte(project + "\x00" + deviceID))
	return v[:]
}

// Bind associates a project-scoped installation with a verified SSO identity.
// Switching accounts on a shared device closes the previous binding before creating the new one.
func Bind(ctx context.Context, db *sql.DB, project, deviceID, issuer, subject string, now time.Time) (BindOutcome, error) {
	if !validClaim(issuer) || !validClaim(subject) {
		return BindOutcome{}, platform.ErrInvalidJSON
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return BindOutcome{}, err
	}
	defer tx.Rollback()

	var userID, status string
	err = tx.QueryRowContext(ctx, "SELECT id,status FROM org_user WHERE sso_issuer=? AND sso_subject=?", issuer, subject).Scan(&userID, &status)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return BindOutcome{}, err
	}
	if err == nil && status == "inactive" {
		return BindOutcome{}, ErrUserInactive
	}
	if saveErr := commitBinding(ctx, tx, project, DeviceDigest(project, deviceID), issuer, subject, "sso", 0, now); saveErr != nil {
		return BindOutcome{}, saveErr
	}
	return BindOutcome{Bound: true, Matched: err == nil, UserID: userID}, nil
}

var (
	ErrBindingDenied   = errors.New("binding not authorized")
	ErrProfileRequired = errors.New("device profile required")
)

// BindEmployee resolves a signed employee ID to the directory's own SSO key.
func BindEmployee(ctx context.Context, db *sql.DB, project, deviceID, id string, now time.Time) error {
	if !IDPattern.MatchString(id) {
		return ErrBindingDenied
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	digest := DeviceDigest(project, deviceID)
	var issuer, subject string
	var updatedAt int64
	var hasProfile bool
	err = tx.QueryRowContext(ctx, `SELECT sso_issuer,sso_subject,updated_at,
 EXISTS (SELECT 1 FROM client_profile WHERE project_id=? AND device_hash=?)
 FROM org_user WHERE id=? AND status='active'`, project, digest, id).Scan(&issuer, &subject, &updatedAt, &hasProfile)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrBindingDenied
	}
	if err != nil {
		return err
	}
	if !hasProfile {
		return ErrProfileRequired
	}
	return commitBinding(ctx, tx, project, digest, issuer, subject, "id_token", updatedAt, now)
}

func commitBinding(ctx context.Context, tx *sql.Tx, project string, digest []byte, issuer, subject, source string, updatedAt int64, now time.Time) error {
	stamp := now.UTC().UnixMilli()
	var activeSeq, boundAt int64
	var curIssuer, curSubject, curSource string
	err := tx.QueryRowContext(ctx, `SELECT seq,sso_issuer,sso_subject,source,bound_at FROM installation_binding
 WHERE project_id=? AND device_hash=? AND unbound_at IS NULL`, project, digest).Scan(&activeSeq, &curIssuer, &curSubject, &curSource, &boundAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		if source == "id_token" && curSource == "sso" {
			return ErrBindingDenied
		}
		// A directory edit can invalidate attribution even for the same identity.
		if source == curSource && curIssuer == issuer && curSubject == subject && boundAt >= updatedAt {
			return nil
		}
		if _, err = tx.ExecContext(ctx, "UPDATE installation_binding SET unbound_at=? WHERE seq=?", stamp, activeSeq); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO installation_binding(project_id,device_hash,sso_issuer,sso_subject,source,bound_at,unbound_at)
 VALUES(?,?,?,?,?,?,NULL)`, project, digest, issuer, subject, source, stamp); err != nil {
		return err
	}
	return tx.Commit()
}

// Unbind ends the active binding for a verified SSO identity on an installation.
func Unbind(ctx context.Context, db *sql.DB, project, deviceID, issuer, subject string, now time.Time) error {
	digest := DeviceDigest(project, deviceID)
	stamp := now.UTC().UnixMilli()
	_, err := db.ExecContext(ctx, `UPDATE installation_binding SET unbound_at=?
 WHERE project_id=? AND device_hash=? AND sso_issuer=? AND sso_subject=? AND unbound_at IS NULL`,
		stamp, project, digest, issuer, subject)
	return err
}

// AdminUnbind lets an administrator revoke an active installation binding by short device prefix.
func AdminUnbind(ctx context.Context, db *sql.DB, actor, project, shortDeviceID string, now time.Time) error {
	stamp := now.UTC().UnixMilli()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `UPDATE installation_binding SET unbound_at=?
 WHERE project_id=? AND substr(lower(hex(device_hash)),1,12)=? AND unbound_at IS NULL`,
		stamp, project, shortDeviceID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	if err = platform.Audit(tx, actor, "org.binding.revoked", "installation", project+":"+shortDeviceID, ""); err != nil {
		return err
	}
	return tx.Commit()
}
