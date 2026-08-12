# mcp-sqlite-scoped

An MCP server that exposes a SQLite database to a model under an explicit table
allowlist, read-only.

It is small on purpose. The interesting part is not the feature list, it is where the
boundary sits and what happens when the code above it is wrong.

## Use

```bash
go build -o mcp-sqlite-scoped .

SQLITE_DB=/path/to/app.db \
SQLITE_TABLES=orders,customers \
./mcp-sqlite-scoped
```

Speaks MCP over stdio. Register it with any MCP client:

```json
{
  "mcpServers": {
    "app-db": {
      "command": "/usr/local/bin/mcp-sqlite-scoped",
      "env": { "SQLITE_DB": "/path/to/app.db", "SQLITE_TABLES": "orders,customers" }
    }
  }
}
```

## Tools

| Tool | What it does |
|---|---|
| `list_tables` | The tables in scope. Tables outside it are not reported at all. |
| `describe_table` | Columns, types, nullability, primary key, for an in-scope table. |
| `query_table` | Rows from an in-scope table with optional equality filters. |

## Three design decisions worth the words

**It does not accept SQL.** `query_table` takes a table, columns, filters and a limit,
and builds the statement itself. Accepting arbitrary SQL means proving a string is safe,
which means parsing SQL, and a SQL parser that is 99% right is a hole. Building the
statement from validated parts leaves nothing to parse and nothing to escape. The
tradeoff is real: no joins, no aggregates. That is a smaller surface, not an oversight.

**Two independent guards, and only one of them is my code.** The allowlist governs
which tables are reachable. Read-only mode governs what can be done to any of them, and
it is enforced by SQLite itself. A bug in the query builder therefore cannot become a
write. A guard that depends entirely on the correctness of the program it guards is
decoration.

**An empty allowlist grants nothing, and the server refuses to start with one.**
Failing open is the failure mode that matters, because a fail-open guard is
indistinguishable from a working one until the day it isn't. Serving zero tables is also
refused: a server that starts healthy and answers everything with "not in scope" gets
debugged in the wrong half.

## Tests

```bash
go test ./...
```

Nine tests. The ones that carry weight are the negative cases, because a guard tested
only against inputs it allows has never been shown to deny anything:

- an out-of-scope table is denied for both `query_table` and `describe_table`
- an empty allowlist grants nothing rather than everything
- the read-only connection rejects a write
- a filter value of `x' OR '1'='1` matches zero rows, because values are bound
- a column name containing a double quote cannot terminate the identifier
- a limit of `0`, `-1` or ten million all clamp to 500
- a missing database fails at startup, not later disguised as a query bug

The suite is mutation-checked: replacing the allowlist test with `return true` turns
three tests red. A suite that stays green when you disarm the guard is not testing it.

## Not included

No writes, no joins, no aggregates, no connection pooling knobs, no auth layer — stdio
MCP inherits the trust of the process that spawned it, and inventing a token check here
would be theatre. Add any of these when a caller actually needs them.

## Licence

MIT.
