package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// fixture builds a throwaway database with one in-scope table and one that is not.
// The out-of-scope table is the point: a guard tested only against tables it allows
// has never been shown to deny anything.
func fixture(t *testing.T) (*sql.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")

	rw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open rw: %v", err)
	}
	_, err = rw.Exec(`
		CREATE TABLE public_notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL, tag TEXT);
		CREATE TABLE secrets     (id INTEGER PRIMARY KEY, token TEXT NOT NULL);
		INSERT INTO public_notes (body, tag) VALUES ('alpha','x'), ('beta','y'), ('gamma','x');
		INSERT INTO secrets (token) VALUES ('do-not-leak');
	`)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	// Close the writer before the read-only handle opens, so the assertions below are
	// about the read-only mode and not about a lock held by this test.
	if err := rw.Close(); err != nil {
		t.Fatalf("close rw: %v", err)
	}
	return nil, path
}

func openFixture(t *testing.T) (*sql.DB, string) {
	t.Helper()
	_, path := fixture(t)
	db, err := openReadOnly(path)
	if err != nil {
		t.Fatalf("openReadOnly: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db, path
}

func TestOutOfScopeTableIsDenied(t *testing.T) {
	scope := NewScope("public_notes")
	_, _, err := scope.BuildQuery("secrets", nil, nil, 10)

	var oos ErrOutOfScope
	if !errors.As(err, &oos) {
		t.Fatalf("querying an out-of-scope table must fail with ErrOutOfScope, got %v", err)
	}
	if oos.Table != "secrets" {
		t.Errorf("error names table %q, want %q", oos.Table, "secrets")
	}
}

func TestDescribeIsScopedToo(t *testing.T) {
	db, _ := openFixture(t)
	scope := NewScope("public_notes")

	if _, err := scope.Describe(db, "secrets"); err == nil {
		t.Fatal("describe_table leaked the schema of an out-of-scope table")
	}
	cols, err := scope.Describe(db, "public_notes")
	if err != nil {
		t.Fatalf("describe in-scope table: %v", err)
	}
	if len(cols) != 3 {
		t.Fatalf("got %d columns, want 3", len(cols))
	}
	if !cols[0].PrimaryKey || cols[0].Name != "id" {
		t.Errorf("first column should be the primary key id, got %+v", cols[0])
	}
	if !cols[1].NotNull {
		t.Error("body is declared NOT NULL and should report as such")
	}
}

func TestEmptyAllowlistGrantsNothing(t *testing.T) {
	// The fail-open case. If a misconfigured scope ever defaults to allowing
	// everything, every other guard in this server is decorative.
	scope := NewScope("")
	if len(scope.Tables()) != 0 {
		t.Fatalf("empty allowlist exposed %v", scope.Tables())
	}
	if _, _, err := scope.BuildQuery("public_notes", nil, nil, 10); err == nil {
		t.Fatal("empty allowlist allowed a query — the guard fails OPEN")
	}
}

func TestReadOnlyConnectionRejectsWrites(t *testing.T) {
	db, _ := openFixture(t)
	_, err := db.Exec(`INSERT INTO public_notes (body) VALUES ('written')`)
	if err == nil {
		t.Fatal("read-only connection accepted a write")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "readonly") {
		t.Logf("write rejected with: %v", err) // message wording is driver-specific
	}
}

func TestQueryReturnsRowsAndFiltersBind(t *testing.T) {
	db, _ := openFixture(t)
	scope := NewScope("public_notes")

	out, err := runQuery(context.Background(), db, scope, queryInput{
		Table:   "public_notes",
		Columns: []string{"body"},
		Filters: []Filter{{Column: "tag", Equals: "x"}},
	})
	if err != nil {
		t.Fatalf("runQuery: %v", err)
	}
	if out.RowCount != 2 {
		t.Fatalf("got %d rows, want 2 (tag='x')", out.RowCount)
	}
	// TEXT must arrive as a string, not as base64-rendered []byte.
	if body, ok := out.Rows[0]["body"].(string); !ok || body != "alpha" {
		t.Errorf("first row body = %#v, want string \"alpha\"", out.Rows[0]["body"])
	}
	if _, leaked := out.Rows[0]["tag"]; leaked {
		t.Error("column projection ignored: tag was returned when only body was asked for")
	}
}

func TestFilterValueCannotInject(t *testing.T) {
	db, _ := openFixture(t)
	scope := NewScope("public_notes")

	// If the value were interpolated rather than bound, this closes the string and
	// makes the predicate always true, returning every row.
	out, err := runQuery(context.Background(), db, scope, queryInput{
		Table:   "public_notes",
		Filters: []Filter{{Column: "tag", Equals: "x' OR '1'='1"}},
	})
	if err != nil {
		t.Fatalf("runQuery: %v", err)
	}
	if out.RowCount != 0 {
		t.Fatalf("injection payload matched %d rows; values are not being bound", out.RowCount)
	}
}

func TestIdentifierQuotingSurvivesAQuote(t *testing.T) {
	// A column name arrives from the caller and cannot be bound as a parameter, so
	// quoting is the only defence. A bare double quote must not terminate the ident.
	got := quoteIdent(`we"ird`)
	if got != `"we""ird"` {
		t.Fatalf("quoteIdent(%q) = %s, want %s", `we"ird`, got, `"we""ird"`)
	}
}

func TestLimitIsClampedNotTrusted(t *testing.T) {
	scope := NewScope("public_notes")
	for _, limit := range []int{0, -1, 10_000_000} {
		q, _, err := scope.BuildQuery("public_notes", nil, nil, limit)
		if err != nil {
			t.Fatalf("limit %d: %v", limit, err)
		}
		if !strings.HasSuffix(q, "LIMIT 500") {
			t.Errorf("limit %d produced %q, want it clamped to 500", limit, q)
		}
	}
}

func TestMissingDatabaseFailsAtStartupNotLater(t *testing.T) {
	// sql.Open is lazy, so without the Ping this returns a healthy-looking handle and
	// the failure surfaces later disguised as a query bug.
	if _, err := openReadOnly(filepath.Join(t.TempDir(), "absent.db")); err == nil {
		t.Fatal("opening a non-existent database read-only should fail immediately")
	}
}

func TestMain(m *testing.M) { os.Exit(m.Run()) }
