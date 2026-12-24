// Package drivertest is the shared conformance suite for [xdb.Driver]
// backends.
//
// A driver module runs the whole suite from one test:
//
//	func TestConformance(t *testing.T) {
//		drivertest.Run(t, func(t *testing.T) xdb.Driver {
//			drv, err := sqlite.Open(t.TempDir())
//			if err != nil {
//				t.Fatal(err)
//			}
//			return drv
//		})
//	}
//
// Use [RunWithOptions] for a backend that serves only the default namespace
// (such as a SQLite ":memory:" store) or that stores times with less than
// nanosecond precision (such as Postgres TIMESTAMPTZ).
//
// [RunBenchmarks] measures the common [xdb.Store] calls against a driver.
//
// The suite calls the [Factory] once for each subtest, wraps the driver in an
// [xdb.Store], and checks behavior through the public [xdb.Store] API. So it
// checks the driver and the Store facade together, the same way callers use
// them. Optional capabilities are detected on the driver: the transaction and
// watch subtests skip when the driver does not implement [xdb.TxDriver] or
// [xdb.WatchDriver], and the migration subtests check [xdb.Plan.SQL] only
// when the driver implements [xdb.MigrationDriver].
//
// # Contract
//
// The suite fixes these behaviors, which the root package documents only in
// part:
//
//   - Errors match the sentinels of package xdb with [errors.Is]: a missing
//     record, attribute, or schema is [xdb.ErrNotFound]; a record that breaks
//     its schema (undeclared attribute in [xdb.ModeStrict], wrong kind,
//     missing or unset Required field, dangling [xdb.Single] edge, link along
//     an undeclared edge or to the wrong target schema) is
//     [xdb.ErrSchemaViolation]; a stale [xdb.IfVersion] is [xdb.ErrConflict].
//   - The first write of a record stamps version 1, and each later write adds
//     1. Put replaces every attribute. Patch on a KV schema creates the
//     record when it does not exist.
//   - Concurrent writes with one [xdb.IfVersion] on one record have exactly
//     one winner. The losers fail with [xdb.ErrConflict] or
//     [xdb.ErrAlreadyExists], not with a lock or busy error. Concurrent links
//     from one record all persist.
//   - Values keep their [xdb.Kind] through a round trip, on strict tables and
//     on KV schemas. JSON values compare as documents, so a backend may
//     reorder keys.
//   - A filter on a missing or null attribute is unknown, so ne and $not do
//     not match it (SQL three-valued logic, the same as [xdb.Filter.Match]).
//     contains, starts_with, and ends_with are case-sensitive and treat % and
//     _ as plain characters.
//   - A dotted filter field reads a path inside a JSON attribute. A value of
//     another JSON type than the operand is not equal to it, and 1 equals 1.0.
//   - [xdb.Store.Aggregate] returns the rows of [xdb.AggOptions.Evaluate], in
//     the same order, and an on_write rollup agrees with the records after
//     every write.
//   - [xdb.Page.NextOffset] is 0 on the last page.
//   - [xdb.Page.NextCursor] is empty on the last page. Pages joined by
//     [xdb.After] equal the unpaginated list for every [xdb.OrderBy], with
//     nulls and ties, and writes before the cursor do not shift them.
//   - [xdb.WatchOptions.Filter] sees the attributes in a put or patch event,
//     and no attributes in any other event.
//   - A [xdb.Single] edge is an attribute that holds the target record ID.
//   - [xdb.Store.Walk] does not return the start record, reports the shortest
//     hop depth of each record, stops on cycles, and caps depth at 16 when
//     [xdb.MaxDepth] is omitted.
//   - Deleting a record removes the links from it and the links to it in the
//     same namespace.
//   - A watch event of a link or unlink carries the URI of the source record.
//     [xdb.Since] replays the events after the cursor from the event log,
//     including events written while nobody watched.
//   - A [xdb.ModeLog] record commits in seq order, so a reader that has seen
//     one seq never misses a lower one. A pruned seq is never used again, _ts
//     never decreases, and a watch of a log uses the seq as its cursor. A
//     watch of the namespace does not see log records, unless it has [xdb.IncludeLogs]. The suite is the same
//     with and without time partitions, and it skips when the driver does not
//     implement [xdb.LogDriver].
package drivertest
