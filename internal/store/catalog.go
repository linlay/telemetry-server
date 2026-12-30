// Package store manages the shared catalog. Error storage remains project-local.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"net/url"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema/catalog.sql
var catalogSQL string

// Serialize read-modify-write transactions. Use a separate read-only pool for
// dashboard queries so a long aggregation cannot stall logins or reports.
func OpenCatalog(path string) (writer, reader *sql.DB, err error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
	q := url.Values{"_pragma": {"busy_timeout(5000)", "foreign_keys(1)"}}
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, nil, err
	}
	db.SetMaxOpenConns(1)
	if err = initCatalog(db); err != nil {
		db.Close()
		return nil, nil, fmt.Errorf("catalog initialization: %w", err)
	}
	q.Set("mode", "ro")
	u.RawQuery = q.Encode()
	ro, err := sql.Open("sqlite", u.String())
	if err == nil {
		ro.SetMaxOpenConns(3)
		err = ro.Ping()
	}
	if err != nil {
		db.Close()
		if ro != nil {
			ro.Close()
		}
		return nil, nil, err
	}
	return db, ro, nil
}

func initCatalog(db *sql.DB) error {
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > 1 {
		return fmt.Errorf("unsupported catalog version %d", version)
	}
	var exists bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='projects')").Scan(&exists); err != nil {
		return err
	}
	if exists {
		if _, err := db.Exec("SELECT id,name,environment,kind,enabled,token_hash FROM projects LIMIT 0"); err != nil {
			return fmt.Errorf("incompatible projects schema, use the original server and migrate a backup first: %w", err)
		}
	}
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return err
	}
	if mode != "wal" {
		return fmt.Errorf("catalog requires WAL, got %s", mode)
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(catalogSQL); err != nil {
		return err
	}
	for _, col := range [][2]string{{"hardware", "'{}'"}, {"device_ref", "''"}, {"device_name", "''"}} {
		var ok bool
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('client_profile') WHERE name=?)", col[0]).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			if _, err = tx.Exec("ALTER TABLE client_profile ADD COLUMN " + col[0] + " TEXT NOT NULL DEFAULT " + col[1]); err != nil {
				return err
			}
		}
	}
	if _, err = tx.Exec("CREATE INDEX IF NOT EXISTS client_profile_by_ref ON client_profile(project_id,device_ref)"); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT OR IGNORE INTO catalog_meta(key,value) VALUES('version_history_since', date('now'))"); err != nil {
		return err
	}
	if version == 0 {
		if _, err = tx.Exec("PRAGMA user_version=1"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func CleanCatalog(ctx context.Context, db *sql.DB, now time.Time) error {
	now = now.UTC()
	for _, job := range []struct {
		query  string
		cutoff any
	}{
		{"DELETE FROM sessions WHERE expires<=?", now.Unix()},
		{"DELETE FROM audit_log WHERE at<=?", now.AddDate(0, 0, -180).UnixMilli()},
		{"DELETE FROM client_profile WHERE last_seen<=?", now.AddDate(0, 0, -90).UnixMilli()},
		{"DELETE FROM client_profile_version_seen WHERE day<?", now.AddDate(0, 0, -90).Format(time.DateOnly)},
		{"DELETE FROM client_profile_daily WHERE day<?", now.AddDate(0, 0, -179).Format(time.DateOnly)},
		{"DELETE FROM usage_device_dedup WHERE day<?", now.AddDate(0, 0, -7).Format(time.DateOnly)},
		{"DELETE FROM usage_daily WHERE day<?", now.AddDate(0, 0, -180).Format(time.DateOnly)},
		{"DELETE FROM usage_startup_daily WHERE day<?", now.AddDate(0, 0, -180).Format(time.DateOnly)},
		{"DELETE FROM feedback WHERE created_at<=?", now.AddDate(0, 0, -180).UnixMilli()},
		{"DELETE FROM installation_binding WHERE unbound_at IS NOT NULL AND unbound_at<=?", now.AddDate(0, 0, -180).UnixMilli()},
		{"DELETE FROM org_usage_batch WHERE day<?", now.AddDate(0, 0, -180).Format(time.DateOnly)},
		{"DELETE FROM org_usage_report WHERE day<?", now.AddDate(0, 0, -180).Format(time.DateOnly)},
		{"DELETE FROM org_usage_daily WHERE day<?", now.AddDate(0, 0, -180).Format(time.DateOnly)},
	} {
		if _, err := db.ExecContext(ctx, job.query, job.cutoff); err != nil {
			return err
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`UPDATE notice SET archived=1,
 shown=(SELECT count(*) FROM notice_receipt WHERE notice_id=notice.id),
 confirmed=(SELECT count(*) FROM notice_receipt WHERE notice_id=notice.id AND confirmed=1)
 WHERE archived=0 AND published>0 AND (ends<=? OR (revoked>0 AND revoked<=?))`,
		now.AddDate(0, 0, -30).UnixMilli(), now.AddDate(0, 0, -30).UnixMilli())
	if err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM notice_receipt WHERE notice_id IN (SELECT id FROM notice WHERE archived=1)"); err != nil {
		return err
	}
	return tx.Commit()
}
