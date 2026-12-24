---
title: Watch
description: Direct, daemonless cross-process change streaming with stateless resume cursors.
package: github.com/xdb-dev/xdb, github.com/xdb-dev/xdb/driver/sqlite, github.com/xdb-dev/xdb/driver/postgres
---

# Watch

`Store.Watch` streams immutable `xdb.Event` values for changes in a [namespace](namespaces.md), [schema](schemas.md), or [record](records.md). Watch reads directly from SQLite or Postgres with stateless resume cursors and no daemon or broker.

## Architecture

Every write transaction (`Put`, `Patch`, `Delete`, `DeleteField`, `Link`, `Unlink`) atomically appends a row to the namespace database's `_xdb_events` table inside the same transaction as the data change. Any process sharing the SQLite file or Postgres database can observe and replay committed events immediately.

```mermaid
sequenceDiagram
  accTitle: Cross-process event streaming and stateless resume
  accDescr: A writer commits a mutation and an _xdb_events row in one transaction. A watcher detects the commit via SQLite PRAGMA data_version or Postgres LISTEN/NOTIFY, queries events after its cursor, and yields immutable Event values.
  participant W as Writer Process
  participant DB as Namespace DB (_xdb_events)
  participant C as Watcher Process
  W->>DB: BEGIN: mutate row + INSERT INTO _xdb_events + COMMIT
  DB-->>C: PRAGMA data_version change (SQLite) or NOTIFY xdb_changes (Postgres)
  C->>DB: SELECT events after cursor
  DB-->>C: Ordered event rows
  C-->>C: Yield xdb.Event with new Cursor()
```

An append to a [log](logs.md) writes no `_xdb_events` row. A watch of a log reads the log itself, with `seq` as the cursor. A watch of a namespace skips logs, unless you pass [`xdb.IncludeLogs`](#including-logs).

## Scopes and Event Structure

`store.Watch(ctx, scope, opts...)` returns a Go `iter.Seq2[xdb.Event, error]`:

| Scope Argument | Watched Resources |
| -------------- | ----------------- |
| `""` | All schemas and records in the default namespace, except logs |
| `"xdb://billing"` | All schemas and records in the `billing` namespace, except logs |
| `"posts"` or `"xdb://billing/invoices"` | All records and links of one schema |
| `"posts/p-1"` | Mutations and outbound links of one record |

Passing an attribute URI (`posts/p-1#title`) returns `xdb.ErrInvalidURI`. Canceling `ctx` or closing the `Store` stops the iterator cleanly without yielding an error.

Each `xdb.Event` exposes:

- `ev.Cursor() string`: opaque stateless resume token scoped to that namespace database.
- `ev.Op() xdb.EventOp`: one of `EventPut` (`"put"`), `EventPatch` (`"patch"`), `EventDelete` (`"delete"`), `EventLink` (`"link"`), `EventUnlink` (`"unlink"`), or `EventAppend` (`"append"`, only from a log).
- `ev.URI() xdb.URI`: full record URI (`Link` and `Unlink` events carry the source record URI).
- `ev.Version() int64`: new stamped record version (`0` for `Append`, `Delete`, and `Many`-edge `Link`/`Unlink`).
- `ev.Data() json.RawMessage`: JSON snapshot of record attributes or link metadata.
- `ev.Time() time.Time`: UTC timestamp of the write.

## Streaming and Resuming in Go

Without `xdb.Since`, `Watch` starts at the current head of `_xdb_events` and streams subsequent commits. Persist `ev.Cursor()` on the client and pass `xdb.Since(lastCursor)` on reconnect to replay every event committed while the watcher was offline:

```go
var lastCursor string

for ev, _ := range store.Watch(ctx, "posts", xdb.Since(lastCursor)) {
	fmt.Println(ev.Op(), ev.URI(), ev.Version(), string(ev.Data()))
	lastCursor = ev.Cursor()
}
```

## Filtering Events

Pass an `xdb.Filter` or `xdb.FilterJSON` to receive only the matching events:

```go
for ev, err := range store.Watch(ctx, "posts", xdb.Eq("status", "published")) {
	if err != nil {
		return err
	}
	fmt.Println(ev.URI())
}
```

The [filter](filters.md) reads the event, not the stored record:

| Event | What the filter sees |
| ----- | -------------------- |
| `put` | All attributes of the record |
| `patch` | Only the attributes that the patch changed. An attribute outside the patch counts as missing |
| `delete`, `link`, `unlink` | No attributes |

Every event also has the system fields `id`, `_version`, and `_updated`. So `{"status":"published"}` skips a patch that changes only `title`, and it skips all deletes. Watch without a filter when you must see each change of a record.

Under a schema or record scope, `Watch` checks the filter fields against the schema and yields `xdb.ErrInvalidFilter` for an undeclared field.

## Including Logs

Pass `xdb.IncludeLogs` to stream the records of every [log](logs.md) in a namespace together with its other changes:

```go
for ev, err := range store.Watch(ctx, "", xdb.IncludeLogs, xdb.Since(lastCursor)) {
	if err != nil {
		return err
	}
	fmt.Println(ev.Op(), ev.URI()) // append xdb:///events/42
	lastCursor = ev.Cursor()
}
```

The watch reads `_xdb_events` and the table of each log. An append still writes no row to `_xdb_events`.

- Order: the events of `_xdb_events` keep their order, and so do the records of each log. Between them, the watch orders the events that are ready at the same time by timestamp.
- Cursor: an opaque text that holds one position for `_xdb_events` and one for each log. It resumes only a watch with `xdb.IncludeLogs`, and a plain cursor returns `xdb.ErrInvalidArgument`. The cursor `"0"` replays everything from the start.
- New logs: the watch finds a log that is created later, and reads it from its first record. A resumed watch does the same for a log that the cursor does not name.
- Recreated logs: a log that you drop and create again starts at `seq` 1. A cursor from before the drop still holds the old position, so it skips the first records of the new log.
- Filter: a filter reads the fields of a log record, with `seq` and `_ts`. An event without the field does not match, so `{"name":"signup"}` selects only the schemas that have a `name`.

On a schema or record scope, `xdb.IncludeLogs` has no effect, and the cursor keeps its plain format.

## Backend Implementations and Cursors

| Mechanism | SQLite (`driver/sqlite`) | Postgres (`driver/postgres`) |
| --------- | ------------------------ | ---------------------------- |
| Wakeup | Dedicated connection checks `PRAGMA data_version` every 25 ms; idle ticks read zero table rows | Dedicated connection runs `LISTEN xdb_changes` with `pg_notify` in write batches + fallback poll (`postgres.WatchPollInterval`, default `2s`) |
| Cursor format | Monotonic integer `seq` (`"42"`) | Snapshot visibility window `"lo/hi/seq"` or `"hi"` (`pg_snapshot` format `xmin:xmax:xip`) |
| Out-of-order commits | Serialized by SQLite write lock (`seq` order equals commit order) | Queries `pg_visible_in_snapshot(txid, ...)` between `lo` and `hi`, so late-committing transactions with lower `seq` values are never skipped |

## Event Log Retention (`EventTTL`)

By default (`EventTTL == 0`), `_xdb_events` retains every event indefinitely. Configure lazy retention when opening the driver so each write deletes events in its namespace older than the TTL inside the same write transaction:

```go
// SQLite: retain 24 hours of watch history.
drv, _ := sqlite.Open("./data", sqlite.EventTTL(24*time.Hour))

// Postgres: retain 7 days of watch history with a 5s fallback poll.
pgDrv, _ := postgres.Open(dsn,
	postgres.EventTTL(7*24*time.Hour),
	postgres.WatchPollInterval(5*time.Second),
)
```

## CLI Streaming

`xdb watch` streams one NDJSON event object per line until interrupted:

```bash
xdb watch posts
xdb watch xdb://billing --since 104
xdb watch posts --filter '{"status":"published"}'
xdb watch --include-logs
```

Example NDJSON line:

```json
{"cursor":"105","op":"put","uri":"xdb:///posts/p-1","version":1,"data":{"author":"u-1","status":"draft","title":"Hello"},"ts":"2026-12-20T12:00:00Z"}
```

## HTTP Streaming

`xdb serve` exposes the same stream over HTTP. `GET /v1/events` returns the events after a cursor as one JSON response, and `GET /v1/watch` streams them as server-sent events. Both accept these query parameters:

| Parameter | Meaning |
| --------- | ------- |
| `scope` | Namespace, schema, or record URI (default namespace when empty) |
| `since` | Cursor of an earlier event |
| `filter` | JSON [filter](filters.md), as in `--filter` |
| `include_logs` | `1` or `true` adds the logs of a namespace |

```bash
curl -G localhost:7777/v1/events -d scope=events --data-urlencode 'filter={"name":"signup"}'
curl -N 'localhost:7777/v1/watch?include_logs=1'
```

`GET /v1/events` returns after 60 ms without an event. A `filter` that skips many thousands of events in a row can take longer, and then the response is empty and its cursor does not move. Use `GET /v1/watch` for such a filter.

`POST /v1/events` applies events to the store. An `append` event adds its `data` to the [log](logs.md) of its URI.

## Related Concepts

- [Namespaces](namespaces.md): Per-namespace `_xdb_events` isolation

- [Logs](logs.md): Append-only schemas and their `seq` cursor

- [Versioning](versioning.md): Record `version` reported on events

- [Drivers](drivers.md): `WatchDriver` and Postgres batched `pg_notify`
