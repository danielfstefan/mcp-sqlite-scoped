package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	_ "modernc.org/sqlite"
)

// openReadOnly opens the database in SQLite's read-only mode.
//
// This is the second of two independent guards, and it is the one that does not
// depend on this program being correct. The scope allowlist governs WHICH tables are
// reachable; read-only mode governs what can be done to any of them, and it is
// enforced by SQLite rather than by code above it. A bug in the query builder cannot
// turn into a write.
func openReadOnly(path string) (*sql.DB, error) {
	dsn := "file:" + url.PathEscape(path) + "?mode=ro"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// sql.Open is lazy; without this the first failure surfaces at an arbitrary later
	// call and looks like a query bug rather than a connection one.
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("open %s read-only: %w", path, err)
	}
	return db, nil
}

type listInput struct{}

type listOutput struct {
	Tables []string `json:"tables"`
}

type describeInput struct {
	Table string `json:"table" jsonschema:"table to describe; must be in scope"`
}

type describeOutput struct {
	Table   string       `json:"table"`
	Columns []ColumnInfo `json:"columns"`
}

type queryInput struct {
	Table   string   `json:"table"             jsonschema:"table to read; must be in scope"`
	Columns []string `json:"columns,omitempty" jsonschema:"columns to return; all columns if omitted"`
	Filters []Filter `json:"filters,omitempty" jsonschema:"equality filters, ANDed together"`
	Limit   int      `json:"limit,omitempty"   jsonschema:"max rows, clamped to 500"`
}

type queryOutput struct {
	Rows      []map[string]any `json:"rows"`
	RowCount  int              `json:"row_count"`
	Truncated bool             `json:"truncated"`
}

func main() {
	dbPath := os.Getenv("SQLITE_DB")
	allow := os.Getenv("SQLITE_TABLES")
	if dbPath == "" {
		log.Fatal("SQLITE_DB not set")
	}
	// An empty allowlist is refused at startup rather than serving zero tables. A
	// server that starts healthy and answers everything with "not in scope" is
	// indistinguishable from a misconfigured one, and someone will debug the wrong half.
	if allow == "" {
		log.Fatal("SQLITE_TABLES not set — an empty allowlist grants nothing; name the tables explicitly")
	}

	db, err := openReadOnly(dbPath)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	scope := NewScope(allow)
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "sqlite-scoped",
		Version: "0.1.0",
	}, nil)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_tables",
		Description: "List the tables this server is scoped to. Tables outside the scope are not reported.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ listInput) (*mcp.CallToolResult, listOutput, error) {
		return nil, listOutput{Tables: scope.Tables()}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "describe_table",
		Description: "Return the columns, types, nullability and primary key of an in-scope table.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in describeInput) (*mcp.CallToolResult, describeOutput, error) {
		cols, err := scope.Describe(db, in.Table)
		if err != nil {
			return nil, describeOutput{}, err
		}
		return nil, describeOutput{Table: in.Table, Columns: cols}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "query_table",
		Description: "Read rows from an in-scope table with optional equality filters. Accepts structured parameters, not SQL.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in queryInput) (*mcp.CallToolResult, queryOutput, error) {
		out, err := runQuery(ctx, db, scope, in)
		return nil, out, err
	})

	// A closed stdin is how an MCP client says goodbye, so EOF is the normal shutdown
	// path and must exit 0. Treating it as fatal makes every clean disconnect look like
	// a crash to whatever supervises this process.
	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil &&
		!errors.Is(err, io.EOF) {
		log.Fatal(err)
	}
}

// runQuery is separate from the tool registration so the tests can drive it directly
// without standing up a transport.
func runQuery(ctx context.Context, db *sql.DB, scope *Scope, in queryInput) (queryOutput, error) {
	q, args, err := scope.BuildQuery(in.Table, in.Columns, in.Filters, in.Limit)
	if err != nil {
		return queryOutput{}, err
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return queryOutput{}, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return queryOutput{}, err
	}

	out := queryOutput{Rows: []map[string]any{}}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return queryOutput{}, err
		}
		m := make(map[string]any, len(cols))
		for i, c := range cols {
			// []byte renders as base64 in JSON, which turns every TEXT column into
			// noise the model has to decode. SQLite hands text back as []byte.
			if b, ok := vals[i].([]byte); ok {
				m[c] = string(b)
			} else {
				m[c] = vals[i]
			}
		}
		out.Rows = append(out.Rows, m)
	}
	if err := rows.Err(); err != nil {
		return queryOutput{}, err
	}
	out.RowCount = len(out.Rows)
	// Report the clamp rather than silently returning a capped set. A truncated result
	// that does not say so is read as the whole table.
	out.Truncated = out.RowCount == maxRows
	return out, nil
}
