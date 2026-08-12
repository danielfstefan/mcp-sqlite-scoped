// Package main implements an MCP server that exposes a SQLite database to a model
// under an explicit table allowlist, read-only.
//
// The design decision worth stating: this server does NOT accept SQL. It accepts a
// structured query and builds the statement itself. Taking arbitrary SQL and trying
// to prove it is safe means parsing SQL, and a parser that is 99% right is a hole.
// Building the statement from validated parts means there is nothing to parse and
// nothing to escape.
package main

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

// Scope is the permission boundary. Everything the model can reach passes through it.
type Scope struct {
	tables map[string]bool
}

// NewScope builds a scope from a comma-separated allowlist. An empty allowlist grants
// nothing — the safe direction. A scope that defaulted to "all tables" when
// misconfigured would fail open, and a fail-open guard looks exactly like a working
// one right up until it matters.
func NewScope(list string) *Scope {
	s := &Scope{tables: map[string]bool{}}
	for _, t := range strings.Split(list, ",") {
		if t = strings.TrimSpace(t); t != "" {
			s.tables[t] = true
		}
	}
	return s
}

// Allows reports whether the table is in scope.
func (s *Scope) Allows(table string) bool { return s.tables[table] }

// Tables returns the allowlist, sorted, so list_tables output is stable across calls.
func (s *Scope) Tables() []string {
	out := make([]string, 0, len(s.tables))
	for t := range s.tables {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// ErrOutOfScope is returned for any table the scope does not cover. It deliberately
// does not distinguish "not allowed" from "does not exist": telling a caller which
// tables exist outside its scope is itself a disclosure.
type ErrOutOfScope struct{ Table string }

func (e ErrOutOfScope) Error() string {
	return fmt.Sprintf("table %q is not in scope", e.Table)
}

// quoteIdent renders a SQLite identifier safely. Table and column names cannot be
// bound as parameters, so they are the one place an injection could land — and the
// allowlist alone is not enough, because column names arrive from the caller too.
func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// Filter is a single equality predicate. Values are always bound, never interpolated.
type Filter struct {
	Column string `json:"column" jsonschema:"column to filter on"`
	Equals string `json:"equals"  jsonschema:"value the column must equal"`
}

// BuildQuery renders a SELECT for an in-scope table plus its bind arguments.
//
// limit is clamped rather than rejected: an unbounded read of a large table is a
// denial-of-service against the caller's own context window, and a hard error on
// limit=0 would just make callers pass limit=1000000 instead.
func (s *Scope) BuildQuery(table string, columns []string, filters []Filter, limit int) (string, []any, error) {
	if !s.Allows(table) {
		return "", nil, ErrOutOfScope{Table: table}
	}
	if limit <= 0 || limit > maxRows {
		limit = maxRows
	}

	sel := "*"
	if len(columns) > 0 {
		q := make([]string, len(columns))
		for i, c := range columns {
			q[i] = quoteIdent(c)
		}
		sel = strings.Join(q, ", ")
	}

	var b strings.Builder
	fmt.Fprintf(&b, "SELECT %s FROM %s", sel, quoteIdent(table))

	args := []any{}
	if len(filters) > 0 {
		clauses := make([]string, len(filters))
		for i, f := range filters {
			clauses[i] = quoteIdent(f.Column) + " = ?"
			args = append(args, f.Equals)
		}
		b.WriteString(" WHERE " + strings.Join(clauses, " AND "))
	}
	fmt.Fprintf(&b, " LIMIT %d", limit)
	return b.String(), args, nil
}

const maxRows = 500

// Describe returns the column names and declared types of an in-scope table.
func (s *Scope) Describe(db *sql.DB, table string) ([]ColumnInfo, error) {
	if !s.Allows(table) {
		return nil, ErrOutOfScope{Table: table}
	}
	// pragma_table_info as a table-valued function so the table name binds as a
	// parameter instead of being pasted into a PRAGMA statement.
	rows, err := db.Query(`SELECT name, type, "notnull", pk FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ColumnInfo
	for rows.Next() {
		var c ColumnInfo
		var notNull, pk int
		if err := rows.Scan(&c.Name, &c.Type, &notNull, &pk); err != nil {
			return nil, err
		}
		c.NotNull, c.PrimaryKey = notNull == 1, pk > 0
		out = append(out, c)
	}
	return out, rows.Err()
}

// ColumnInfo is one column of a described table.
type ColumnInfo struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	NotNull    bool   `json:"not_null"`
	PrimaryKey bool   `json:"primary_key"`
}
