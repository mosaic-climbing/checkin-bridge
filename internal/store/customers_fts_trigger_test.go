package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/jmoiron/sqlx"
)

// The FTS update trigger must skip rows whose searchable text is unchanged:
// its DELETE scans the whole index, so firing on every row of the daily
// directory sync is quadratic. A re-index is a delete plus an insert, which
// always moves the row to a new rowid when a later row exists, so the rowid
// tells us whether the trigger body ran.

func ftsRowID(t *testing.T, db *sqlx.DB, redpointID string) int64 {
	t.Helper()
	var ids []int64
	if err := db.Select(&ids, `SELECT rowid FROM customers_fts WHERE redpoint_id = ?`, redpointID); err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 {
		t.Fatalf("customer %s has %d index rows, want 1", redpointID, len(ids))
	}
	return ids[0]
}

func TestCustomersFTS_ReindexesOnlyWhenSearchableFieldsChange(t *testing.T) {
	base := Customer{
		RedpointID: "r1", FirstName: "Alice", LastName: "Smith",
		Email: "alice@example.com", Barcode: "B1", ExternalID: "E1",
		Active: true, UpdatedAt: "2026-01-01T00:00:00Z",
	}
	tests := []struct {
		name        string
		change      func(*Customer)
		wantReindex bool
		search      string // must find r1 afterwards
	}{
		{"identical", func(*Customer) {}, false, "smith"},
		{"updated_at only", func(c *Customer) { c.UpdatedAt = "2026-01-02T00:00:00Z" }, false, "smith"},
		{"active only", func(c *Customer) { c.Active = false }, false, "smith"},
		{"first name", func(c *Customer) { c.FirstName = "Alicia" }, true, "alicia"},
		{"last name", func(c *Customer) { c.LastName = "Jones" }, true, "jones"},
		{"email", func(c *Customer) { c.Email = "new@example.com" }, true, "new"},
		{"barcode", func(c *Customer) { c.Barcode = "ZZ9" }, true, "zz9"},
		{"external id", func(c *Customer) { c.ExternalID = "XX7" }, true, "xx7"},
		{"field cleared", func(c *Customer) { c.Barcode = "" }, true, "smith"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := testStore(t)
			ctx := context.Background()
			other := Customer{RedpointID: "r2", FirstName: "Bob", LastName: "Other"}
			if err := s.UpsertCustomerBatch(ctx, []Customer{base, other}); err != nil {
				t.Fatal(err)
			}
			before := ftsRowID(t, s.db, "r1")

			next := base
			tt.change(&next)
			if err := s.UpsertCustomerBatch(ctx, []Customer{next}); err != nil {
				t.Fatal(err)
			}

			if got := ftsRowID(t, s.db, "r1") != before; got != tt.wantReindex {
				t.Errorf("reindexed = %v, want %v", got, tt.wantReindex)
			}
			hits, err := s.SearchCustomersFTS(ctx, tt.search, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(hits) != 1 || hits[0].RedpointID != "r1" {
				t.Errorf("search %q = %+v, want only r1", tt.search, hits)
			}
			// The base row must still be written even when indexing is skipped.
			got, err := s.GetCustomerByID(ctx, "r1")
			if err != nil {
				t.Fatal(err)
			}
			if got == nil || got.UpdatedAt != next.UpdatedAt || got.Active != next.Active {
				t.Errorf("customer row = %+v, want updated_at %q active %v", got, next.UpdatedAt, next.Active)
			}
		})
	}
}

// Existing installs are at version 4 with a populated index. The upgrade must
// replace the trigger without losing or duplicating index rows.
func TestCacheMigration5_UpgradesExistingInstall(t *testing.T) {
	db, err := sqlx.Open("sqlite", filepath.Join(t.TempDir(), "cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	if err := migrateWith(db, cacheMigrations[:4], "cache"); err != nil {
		t.Fatal(err)
	}
	db.MustExec(`INSERT INTO customers (redpoint_id, first_name, last_name) VALUES ('r1','Alice','Smith'), ('r2','Bob','Other')`)

	before := ftsRowID(t, db, "r1")
	db.MustExec(`UPDATE customers SET updated_at = 'a' WHERE redpoint_id = 'r1'`)
	if ftsRowID(t, db, "r1") == before {
		t.Fatal("v4 trigger should re-index unchanged rows; this test no longer proves anything")
	}

	if err := migrateWith(db, cacheMigrations, "cache"); err != nil {
		t.Fatal(err)
	}
	before = ftsRowID(t, db, "r1")
	db.MustExec(`UPDATE customers SET updated_at = 'b' WHERE redpoint_id = 'r1'`)
	if ftsRowID(t, db, "r1") != before {
		t.Error("unchanged row was re-indexed after the upgrade")
	}
	db.MustExec(`UPDATE customers SET last_name = 'Jones' WHERE redpoint_id = 'r1'`)
	var name string
	if err := db.Get(&name, `SELECT name FROM customers_fts WHERE redpoint_id = 'r1'`); err != nil {
		t.Fatal(err)
	}
	if name != "Alice Jones" {
		t.Errorf("indexed name = %q, want Alice Jones", name)
	}
}
