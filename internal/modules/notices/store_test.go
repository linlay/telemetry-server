package notices

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/linlay/error-hub-server/internal/modules/rollout"
	"github.com/linlay/error-hub-server/internal/platform"
	"github.com/linlay/error-hub-server/internal/store"
)

func TestRulesAndPeak(t *testing.T) {
	db, reader, err := store.OpenCatalog(filepath.Join(t.TempDir(), "catalog.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	defer reader.Close()
	if _, err = db.Exec("INSERT INTO projects(id,name,kind,environment,enabled) VALUES('opaque','desktop','client','',1)"); err != nil {
		t.Fatal(err)
	}
	save := func(in Change) error {
		return Save(t.Context(), db, "opaque", "admin", in, true, true, time.UnixMilli(100))
	}
	draft := func(start, end int) Change {
		return Change{Action: "save", Draft: []byte(fmt.Sprintf(`{"title":"标题","body":"body","scope":"all","startsAt":%d,"endsAt":%d}`, start, end))}
	}
	for _, change := range []string{`"scope":"targeted","rule":{"percent":100}`, `"scope":"targeted","rule":{"percent":25,"subjects":[]}`, `"scope":"all","rule":{"percent":1}`} {
		c := draft(200, 500)
		c.Draft = []byte(strings.Replace(string(c.Draft), `"scope":"all"`, change, 1))
		if save(c) != platform.ErrInvalidJSON {
			t.Fatal(change)
		}
	}
	for _, v := range []string{strings.Repeat("长", 121), strings.Repeat("x", 4001)} {
		c := draft(200, 500)
		field := "标题"
		if len(v) > 4000 {
			field = `"body":"body"`
			v = `"body":"` + v + `"`
		}
		c.Draft = []byte(strings.Replace(string(c.Draft), field, v, 1))
		if save(c) != platform.ErrInvalidJSON {
			t.Fatal("content limit")
		}
	}
	publish := func(id int64) error { return save(Change{Action: "publish", ID: id, Revision: 1, ConfirmAll: true}) }
	for i := int64(1); i <= 51; i++ {
		c := draft(200, 500)
		if i == 22 {
			c = draft(500, 600)
		}
		if err = save(c); err != nil {
			t.Fatal(err)
		}
		if i <= 19 || i == 22 {
			if err = publish(i); err != nil {
				t.Fatal(err)
			}
		}
	}
	if save(Change{Action: "publish", ID: 20, Revision: 1}) != platform.ErrInvalidJSON {
		t.Fatal("missing explicit confirmation")
	}
	results := make(chan error, 2)
	for _, id := range []int64{20, 21} {
		go func() { results <- publish(id) }()
	}
	a, b := <-results, <-results
	if !(a == nil && b == ErrCapacity || b == nil && a == ErrCapacity) {
		t.Fatal(a, b)
	}
	if save(Change{Action: "test", Subject: "A", ID: 23, Revision: 1}) != ErrCapacity {
		t.Fatal("test exceeds peak")
	}
	if save(Change{Action: "revoke", ID: 1, Revision: 2}) != nil || publish(23) != nil {
		t.Fatal("revoke should free capacity")
	}
	c := draft(300, 400)
	c.ID = 24
	c.Revision = 1
	for range 2 {
		go func() { results <- save(c) }()
	}
	a, b = <-results, <-results
	if !(a == nil && b == rollout.ErrConflict || b == nil && a == rollout.ErrConflict) {
		t.Fatal(a, b)
	}
	page, err := List(t.Context(), reader, "opaque", 52)
	if err != nil || len(page) != 51 || page[49].ID != 2 {
		t.Fatal("first page", err)
	}
	page, err = List(t.Context(), reader, "opaque", page[49].ID)
	if err != nil || len(page) != 1 || page[0].ID != 1 {
		t.Fatal("last page", err)
	}
}
