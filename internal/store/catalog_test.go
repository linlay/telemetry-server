package store

import (
	"path/filepath"
	"testing"
)

func TestProfileUpgrade(t *testing.T) {
	db, reader, err := OpenCatalog(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	defer reader.Close()
	if _, err = db.Exec("ALTER TABLE client_profile DROP COLUMN hardware"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("DROP INDEX IF EXISTS client_profile_by_ref"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("ALTER TABLE client_profile DROP COLUMN device_ref"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("ALTER TABLE client_profile DROP COLUMN device_name"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = initCatalog(db); err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec("SELECT hardware,device_ref,device_name FROM client_profile LIMIT 0"); err != nil {
			t.Fatal(err)
		}
	}
}
