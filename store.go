package xdb

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"time"
)

// Session is the shared read/write/edge interface implemented by both
// [*Store] and [*Tx]. Accept Session in helper functions and [Collection] so
// the same code runs both inside and outside a transaction.
type Session interface {
	Get(ctx context.Context, uri string, opts ...GetOption) (Record, error)
	GetMany(ctx context.Context, uris []string, opts ...GetOption) (map[string]Record, error)
	GetField(ctx context.Context, uri string) (Value, error)
	List(ctx context.Context, uri string, opts ...ListOption) (Page[Record], error)
	Scan(ctx context.Context, uri string, opts ...ListOption) iter.Seq2[Record, error]
	Count(ctx context.Context, uri string, opts ...ListOption) (int64, error)
	Aggregate(ctx context.Context, uri string, opts ...AggOption) ([]Row, error)
	Append(ctx context.Context, schemaURI string, rec Record) (Record, error)
	AppendMany(ctx context.Context, schemaURI string, recs []Record) ([]Record, error)
	Put(ctx context.Context, rec Record, opts ...WriteOption) (Record, error)
	PutMany(ctx context.Context, recs []Record) ([]Record, error)
	Patch(ctx context.Context, rec Record, opts ...WriteOption) (Record, error)
	Delete(ctx context.Context, uri string, opts ...WriteOption) error
	DeleteMany(ctx context.Context, uris []string) error
	DeleteField(ctx context.Context, uri string, opts ...WriteOption) error
	Link(ctx context.Context, src, edge, dst string, opts ...LinkOption) error
	Unlink(ctx context.Context, src, edge, dst string) error
	Neighbors(ctx context.Context, src, edge string, opts ...ListOption) (Page[Link], error)
	Backlinks(ctx context.Context, dst, schemaEdge string, opts ...ListOption) (Page[Link], error)
	Walk(ctx context.Context, src, edge string, opts ...WalkOption) ([]WalkNode, error)
}

// Store is the primary storage-neutral handle for namespaces, schemas,
// records, attributes, edges, transactions, declarative migrations, and watch.
//
// Store validates every request before it reaches the [Driver]: URI shapes,
// schema rules on writes, filters, and edge declarations. It detects the
// optional [TxDriver], [WalkDriver], [MigrationDriver], and [WatchDriver]
// capabilities and falls back to pure Go code where one is absent.
type Store struct {
	drv Driver
}

// Tx is a concrete single-namespace transaction handle with the same
// read/write/edge verbs as [Store]. All operations inside [Store.Tx] commit or
// roll back atomically.
type Tx struct {
	ns  string
	drv Driver
}

// Open wraps a backend [Driver] (such as sqlite.Open or postgres.Open) in a
// [Store].
func Open(drv Driver) (*Store, error) {
	if drv == nil {
		return nil, &Error{
			Code:    CodeInvalidArgument,
			Message: "driver must not be nil",
			Err:     ErrInvalidArgument,
		}
	}
	return &Store{drv: drv}, nil
}

// Close releases underlying driver resources.
func (s *Store) Close() error {
	return s.drv.Close()
}

func (s *Store) ops() ops {
	return ops{drv: s.drv}
}

// --- Namespaces & Schemas ---

// ListNamespaces returns all known namespace names in deterministic order.
func (s *Store) ListNamespaces(ctx context.Context) ([]string, error) {
	nss, err := s.drv.ListNamespaces(ctx)
	if err != nil {
		return nil, err
	}

	sorted := slices.Clone(nss)
	slices.Sort(sorted)
	return sorted, nil
}

// Define is single-schema additive shorthand: it plans and applies def within
// its namespace without [AllowDestructive]. Use [Store.Plan] and [Store.Apply]
// for multi-schema declarative migrations or destructive changes.
//
// The other schemas of the namespace stay as they are. A change that
// [DiffSchemas] classifies as destructive returns [ErrDestructiveMigration].
func (s *Store) Define(ctx context.Context, def SchemaDef) error {
	if err := def.Validate(); err != nil {
		return err
	}

	ns := def.URI().NS()
	if err := validateNS(ns); err != nil {
		return err
	}

	current, err := s.drv.ListSchemas(ctx, ns)
	if err != nil {
		return err
	}

	desired := make([]SchemaDef, 0, len(current)+1)
	for _, cur := range current {
		if cur.URI().Schema() == def.URI().Schema() {
			continue
		}
		desired = append(desired, inNamespace(cur, ns))
	}
	desired = append(desired, def)

	plan, err := s.Plan(ctx, ns, desired...)
	if err != nil {
		return err
	}
	return s.Apply(ctx, plan)
}

// GetSchema returns the immutable [SchemaDef] at uri (e.g. "xdb:///posts").
func (s *Store) GetSchema(ctx context.Context, uri string) (SchemaDef, error) {
	u, err := parseSchemaURI(uri)
	if err != nil {
		return SchemaDef{}, err
	}
	return s.drv.GetSchema(ctx, u)
}

// ListSchemas lists all schemas in ns (empty for default namespace).
func (s *Store) ListSchemas(ctx context.Context, ns string) ([]SchemaDef, error) {
	if err := validateNS(ns); err != nil {
		return nil, err
	}
	return s.drv.ListSchemas(ctx, ns)
}

// DeleteSchema deletes a schema and its stored data.
func (s *Store) DeleteSchema(ctx context.Context, uri string) error {
	u, err := parseSchemaURI(uri)
	if err != nil {
		return err
	}
	return s.drv.DeleteSchema(ctx, u)
}

// Plan diffs desired declarative schemas against the current state of
// namespace ns (empty = default namespace) without modifying storage.
// All schemas in desired must belong to ns (or have an empty NS).
//
// Plan validates each schema and sets its namespace to ns. A [MigrationDriver]
// builds the plan and its SQL. Without one, Plan returns the pure
// [DiffSchemas] changes, and only [Store.Apply] on the same Store can apply
// that plan.
func (s *Store) Plan(ctx context.Context, ns string, schemas ...SchemaDef) (Plan, error) {
	desired, err := normalizeSchemas(ns, schemas)
	if err != nil {
		return Plan{}, err
	}

	if md, ok := s.drv.(MigrationDriver); ok {
		return md.PlanSchemas(ctx, ns, desired)
	}

	current, err := s.drv.ListSchemas(ctx, ns)
	if err != nil {
		return Plan{}, err
	}

	plan := NewPlan(ns, DiffSchemas(current, desired), nil)
	if !plan.IsEmpty() {
		byName := make(map[string]SchemaDef, len(desired))
		for _, def := range desired {
			byName[def.URI().Schema()] = def
		}
		plan.desired = byName
	}
	return plan, nil
}

// Apply executes a single-namespace migration [Plan]. Destructive changes
// return [ErrDestructiveMigration] unless [AllowDestructive] is supplied.
//
// [DryRun] checks the plan and changes nothing. A [MigrationDriver] runs the
// plan. Without one, Apply writes the schema metadata with
// [Driver.DefineSchema] and [Driver.DeleteSchema].
func (s *Store) Apply(ctx context.Context, plan Plan, opts ...ApplyOption) error {
	if err := validateNS(plan.NS()); err != nil {
		return err
	}

	var ao ApplyOptions
	for _, opt := range opts {
		if opt != nil {
			opt.applyMigrate(&ao)
		}
	}

	refused := plan.HasDestructive() && !ao.AllowDestructive
	if refused {
		return destructiveError(plan)
	}
	if ao.DryRun {
		return nil
	}

	if md, ok := s.drv.(MigrationDriver); ok {
		return md.ApplyPlan(ctx, plan, ao)
	}
	return s.applyMetadata(ctx, plan)
}

// applyMetadata applies plan without a [MigrationDriver]: it defines each
// changed schema and deletes each dropped schema.
func (s *Store) applyMetadata(ctx context.Context, plan Plan) error {
	if plan.IsEmpty() {
		return nil
	}

	if plan.desired == nil {
		return invalidArg(
			ErrInvalidArgument,
			"",
			"plan for namespace %q was not built by Plan on this store",
			plan.NS(),
		)
	}

	done := map[string]bool{}
	for c := range plan.Changes() {
		name := c.Schema().Schema()
		if done[name] {
			continue
		}
		done[name] = true

		if err := s.applySchemaChange(ctx, plan.NS(), name, c.Kind(), plan.desired); err != nil {
			return err
		}
	}

	return nil
}

func (s *Store) applySchemaChange(
	ctx context.Context,
	ns string,
	name string,
	kind ChangeKind,
	desired map[string]SchemaDef,
) error {
	def, ok := desired[name]
	if kind == ChangeDropSchema {
		err := s.drv.DeleteSchema(ctx, URI{ns: ns, schema: name})
		recreate := err == nil && ok
		if !recreate {
			return err
		}
	}
	if !ok {
		return invalidArg(ErrInvalidArgument, "", "plan changes schema %q, which it does not declare", name)
	}
	return s.drv.DefineSchema(ctx, def)
}

// normalizeSchemas validates schemas for a plan of namespace ns and returns
// copies that belong to ns.
func normalizeSchemas(ns string, schemas []SchemaDef) ([]SchemaDef, error) {
	if err := validateNS(ns); err != nil {
		return nil, err
	}

	out := make([]SchemaDef, 0, len(schemas))
	seen := make(map[string]bool, len(schemas))

	for _, def := range schemas {
		if err := def.Validate(); err != nil {
			return nil, err
		}

		uri := def.URI()
		otherNS := uri.NS() != "" && uri.NS() != ns
		if otherNS {
			return nil, invalidArg(
				ErrInvalidArgument,
				uri.String(),
				"schema %q belongs to namespace %q, not the plan namespace %q",
				uri.Schema(),
				uri.NS(),
				ns,
			)
		}

		name := uri.Schema()
		if seen[name] {
			return nil, invalidArg(ErrInvalidArgument, uri.String(), "schema %q is declared twice", name)
		}
		seen[name] = true

		out = append(out, inNamespace(def, ns))
	}
	if err := checkRollupTables(out); err != nil {
		return nil, err
	}
	if err := checkLogNames(out); err != nil {
		return nil, err
	}
	return out, nil
}

// inNamespace returns a copy of def that belongs to namespace ns.
func inNamespace(def SchemaDef, ns string) SchemaDef {
	def.uri = URI{
		ns:     ns,
		schema: def.uri.schema,
	}
	return def
}

func destructiveError(plan Plan) error {
	var steps []string
	for c := range plan.Changes() {
		if c.Destructive() {
			steps = append(steps, c.Detail())
		}
	}

	return &Error{
		Code:    CodeDestructiveMigration,
		Message: "plan has destructive changes: " + strings.Join(steps, "; "),
		Hint:    "review the plan, then pass xdb.AllowDestructive to apply it",
		Err:     ErrDestructiveMigration,
	}
}

// --- Records & Attributes ---

// Get fetches one immutable [Record] by URI (e.g. "xdb:///posts/p-1").
func (s *Store) Get(ctx context.Context, uri string, opts ...GetOption) (Record, error) {
	return s.ops().get(ctx, uri, opts)
}

// GetMany fetches multiple immutable [Record]s by URI in batched queries per
// namespace. Missing records are omitted from the returned map. Keys are
// canonical record URIs ([Record.URI].String()).
func (s *Store) GetMany(ctx context.Context, uris []string, opts ...GetOption) (map[string]Record, error) {
	return s.ops().getMany(ctx, uris, opts)
}

// GetField fetches a single attribute by attr URI (e.g. "xdb:///prefs/u-1#theme").
func (s *Store) GetField(ctx context.Context, uri string) (Value, error) {
	return s.ops().getField(ctx, uri)
}

// List queries records under a schema URI with JSON query filters, ordering,
// and pagination. All [Filter] and [FilterJSON] options are parsed and
// AND-combined before calling the driver.
//
// Pass [Page.NextCursor] as [After] to read the next page. To read every
// record, use [Store.Scan].
func (s *Store) List(ctx context.Context, uri string, opts ...ListOption) (Page[Record], error) {
	return s.ops().list(ctx, uri, opts)
}

// Put creates or replaces rec (full record write) and returns the newly
// stamped immutable [Record]. rec.Version() is ignored; pass [IfVersion] for
// optimistic concurrency.
//
// Put checks rec against its schema. A field that is omitted or null gets its
// [Default]. Every [Required] field and [Required] [Single] edge must then
// have a value. Each value must match its field [Kind], and a [Single] edge
// holds the target record ID as a string. A [ModeStrict] schema rejects
// undeclared attributes; a [ModeKV] schema accepts arbitrary attributes.
// Errors match [ErrSchemaViolation].
func (s *Store) Put(ctx context.Context, rec Record, opts ...WriteOption) (Record, error) {
	return s.ops().put(ctx, rec, opts)
}

// PutMany creates or replaces multiple records in batched transactions per
// namespace and returns the newly stamped immutable [Record]s in the same
// order as recs. Every record is validated against its schema before any
// write runs.
func (s *Store) PutMany(ctx context.Context, recs []Record) ([]Record, error) {
	return s.ops().putMany(ctx, recs)
}

// Patch updates only the attributes present on rec and returns the newly
// stamped immutable [Record].
//
// Attributes set to [KindNull] (via Attr(name, nil)) are unset/nulled; omitted
// attributes remain untouched. rec.Version() is ignored; pass [IfVersion] for
// optimistic concurrency.
//
// Patch checks the present attributes like [Store.Put], applies no defaults,
// and rejects a null on a [Required] field or edge.
func (s *Store) Patch(ctx context.Context, rec Record, opts ...WriteOption) (Record, error) {
	return s.ops().patch(ctx, rec, opts)
}

// Delete removes a record by URI.
func (s *Store) Delete(ctx context.Context, uri string, opts ...WriteOption) error {
	return s.ops().delete(ctx, uri, opts)
}

// DeleteMany removes multiple records by URI in batched transactions per
// namespace. Missing records are ignored.
func (s *Store) DeleteMany(ctx context.Context, uris []string) error {
	return s.ops().deleteMany(ctx, uris)
}

// DeleteField removes one attribute by attr URI (e.g. "xdb:///prefs/u-1#theme").
// A [Required] field or edge cannot be removed.
func (s *Store) DeleteField(ctx context.Context, uri string, opts ...WriteOption) error {
	return s.ops().deleteField(ctx, uri, opts)
}

// --- Edges & Graph Traversal ---

// Link creates or updates a directed edge declared on src's schema.
// For polymorphic ("*") edges pointing across namespaces, target deletion does
// not cascade transactionally (weak reference across namespace DBs).
//
// edge must be a [Many] edge. A typed edge needs dst in its target schema and
// in the namespace of src. Errors match [ErrSchemaViolation].
func (s *Store) Link(ctx context.Context, src, edge, dst string, opts ...LinkOption) error {
	return s.ops().link(ctx, src, edge, dst, opts)
}

// Unlink removes a directed edge.
func (s *Store) Unlink(ctx context.Context, src, edge, dst string) error {
	return s.ops().unlink(ctx, src, edge, dst)
}

// Neighbors returns outbound links from src along edge.
// Pass [IncludeRecords] to hydrate each [Link.Record] with the destination
// record; [Filter] and [OrderBy] apply to linked record fields when hydrated
// or edge properties otherwise.
func (s *Store) Neighbors(ctx context.Context, src, edge string, opts ...ListOption) (Page[Link], error) {
	return s.ops().neighbors(ctx, src, edge, opts)
}

// Backlinks returns inbound links pointing to dst along schemaEdge, which may
// be same-namespace ("posts.tags") or namespace-qualified
// ("main/posts.mentions"). Pass [IncludeRecords] to hydrate each [Link.Record]
// with the source record.
//
// A qualifier with an empty namespace ("/posts.mentions") selects the default
// namespace.
func (s *Store) Backlinks(ctx context.Context, dst, schemaEdge string, opts ...ListOption) (Page[Link], error) {
	return s.ops().backlinks(ctx, dst, schemaEdge, opts)
}

// Walk performs a cycle-safe multi-hop traversal from src along edge.
// When [MaxDepth] is omitted or <= 0, a default depth cap (16) is enforced.
//
// Walk returns each reached record once, at its minimum hop depth, ordered by
// depth and then URI. src itself is not returned. Without a [WalkDriver],
// Walk runs a breadth-first search over [Driver.Neighbors]: it follows edge
// through records of src's schema, and a reached record of another schema is
// a leaf.
func (s *Store) Walk(ctx context.Context, src, edge string, opts ...WalkOption) ([]WalkNode, error) {
	return s.ops().walk(ctx, src, edge, opts)
}

// --- Transactions & Watch ---

// Tx executes fn inside an atomic transaction on namespace ns (empty = default
// namespace). Because each namespace is backed by its own database on SQLite
// and Postgres, touching another namespace inside fn returns
// [ErrCrossNamespaceTx].
//
// A URI is inside the transaction when its namespace equals ns exactly. A
// driver without [TxDriver] returns [ErrUnsupported].
func (s *Store) Tx(ctx context.Context, ns string, fn func(tx *Tx) error) error {
	if err := validateNS(ns); err != nil {
		return err
	}
	if fn == nil {
		return invalidArg(ErrInvalidArgument, "", "transaction function must not be nil")
	}

	td, ok := s.drv.(TxDriver)
	if !ok {
		return unsupportedOp("transactions")
	}

	return td.Tx(ctx, ns, func(drv Driver) error {
		tx := &Tx{
			ns:  ns,
			drv: drv,
		}
		return fn(tx)
	})
}

// Watch streams immutable change events under scope (a single-namespace
// namespace, schema, or record URI) directly from the store with no daemon,
// cron, or server-side consumer state. Cursors are scoped to that namespace DB.
//
// An empty scope watches the default namespace. A driver without
// [WatchDriver] yields one [ErrUnsupported] error.
//
// [Filter] and [FilterJSON] options keep only the matching events. A filter
// reads the attributes in the event itself, plus id, _version, and _updated.
// So a patch event matches on the attributes that the patch changed, and a
// delete, link, or unlink event has no attributes. Under a schema or record
// scope, a filter on a field that the schema does not declare yields
// [ErrInvalidFilter].
//
// A namespace scope skips the records of [ModeLog] schemas, unless opts has
// [IncludeLogs].
func (s *Store) Watch(ctx context.Context, scope string, opts ...WatchOption) iter.Seq2[Event, error] {
	u, err := parseWatchScope(scope)
	if err != nil {
		return errorSeq(err)
	}

	wd, ok := s.drv.(WatchDriver)
	if !ok {
		return errorSeq(unsupportedOp("watch"))
	}

	var wo WatchOptions
	for _, opt := range opts {
		if opt != nil {
			opt.applyWatch(&wo)
		}
	}

	wo.IncludeLogs = wo.IncludeLogs && u.Schema() == ""
	wo.Filter, err = resolveFilter(wo.Filter, wo.rawFilters)
	if err != nil {
		return errorSeq(err)
	}
	wo.rawFilters = nil
	if wo.Filter == nil {
		return wd.Watch(ctx, u, wo)
	}

	return func(yield func(Event, error) bool) {
		if err := s.checkWatchFilter(ctx, u, *wo.Filter); err != nil {
			yield(Event{}, err)
			return
		}
		wd.Watch(ctx, u, wo)(yield)
	}
}

// checkWatchFilter checks the operands of f and, under a schema or record
// scope, its fields. No SQL compiler sees a watch filter, so a mistake would
// otherwise match nothing in silence.
func (s *Store) checkWatchFilter(ctx context.Context, scope URI, f Filter) error {
	if _, err := f.MarshalJSON(); err != nil {
		return filterError(err)
	}
	if scope.Schema() == "" {
		return nil
	}

	def, err := s.drv.GetSchema(ctx, scope.SchemaURI())
	if err != nil {
		return err
	}
	if def.Mode() == ModeKV {
		return nil
	}
	return checkFilterFields(def, f)
}

// checkFilterFields rejects a term of f on an attribute that records of def
// cannot hold.
func checkFilterFields(def SchemaDef, f Filter) error {
	if f.isLeaf() {
		_, isField := def.Field(f.field)
		e, isEdge := def.Edge(f.field)
		isSingle := isEdge && e.Cardinality() == Single
		_, isSystem := systemField(def, f.field)
		if !isField && !isSingle && !isSystem && !isJSONPath(def, f.field) {
			return invalidFilter("unknown field %q", f.field)
		}
		return nil
	}

	if f.not != nil {
		return checkFilterFields(def, *f.not)
	}
	for _, t := range slices.Concat(f.and, f.or) {
		if err := checkFilterFields(def, t); err != nil {
			return err
		}
	}
	return nil
}

// isJSONPath reports whether field is a path into a [JSON] field of def.
func isJSONPath(def SchemaDef, field string) bool {
	attr, _, ok := SplitJSONPath(field)
	if !ok {
		return false
	}

	fd, ok := def.Field(attr)
	return ok && fd.Kind() == JSON
}

func parseWatchScope(scope string) (URI, error) {
	if scope == "" {
		return URI{}, nil
	}

	u, err := ParseURI(scope)
	if err != nil {
		return URI{}, err
	}
	if u.Attr() != "" {
		return URI{}, invalidArg(ErrInvalidURI, scope, "invalid watch scope: want a namespace, schema, or record URI")
	}
	return u, nil
}

func errorSeq(err error) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		yield(Event{}, err)
	}
}

// --- Tx methods (implements Session) ---

func (t *Tx) ops() ops {
	return ops{
		drv:    t.drv,
		ns:     t.ns,
		scoped: true,
	}
}

// Get fetches one record inside the transaction. See [Store.Get].
func (t *Tx) Get(ctx context.Context, uri string, opts ...GetOption) (Record, error) {
	return t.ops().get(ctx, uri, opts)
}

// GetMany fetches multiple records inside the transaction. All URIs must
// belong to the transaction namespace. See [Store.GetMany].
func (t *Tx) GetMany(ctx context.Context, uris []string, opts ...GetOption) (map[string]Record, error) {
	return t.ops().getMany(ctx, uris, opts)
}

// GetField fetches one attribute inside the transaction. See [Store.GetField].
func (t *Tx) GetField(ctx context.Context, uri string) (Value, error) {
	return t.ops().getField(ctx, uri)
}

// List queries records inside the transaction. See [Store.List].
func (t *Tx) List(ctx context.Context, uri string, opts ...ListOption) (Page[Record], error) {
	return t.ops().list(ctx, uri, opts)
}

// Put writes a full record inside the transaction. See [Store.Put].
func (t *Tx) Put(ctx context.Context, rec Record, opts ...WriteOption) (Record, error) {
	return t.ops().put(ctx, rec, opts)
}

// PutMany writes multiple records inside the transaction. All records must
// belong to the transaction namespace. See [Store.PutMany].
func (t *Tx) PutMany(ctx context.Context, recs []Record) ([]Record, error) {
	return t.ops().putMany(ctx, recs)
}

// Patch updates attributes inside the transaction. See [Store.Patch].
func (t *Tx) Patch(ctx context.Context, rec Record, opts ...WriteOption) (Record, error) {
	return t.ops().patch(ctx, rec, opts)
}

// Delete removes a record inside the transaction. See [Store.Delete].
func (t *Tx) Delete(ctx context.Context, uri string, opts ...WriteOption) error {
	return t.ops().delete(ctx, uri, opts)
}

// DeleteMany removes multiple records inside the transaction. All URIs must
// belong to the transaction namespace. See [Store.DeleteMany].
func (t *Tx) DeleteMany(ctx context.Context, uris []string) error {
	return t.ops().deleteMany(ctx, uris)
}

// DeleteField removes an attribute inside the transaction. See [Store.DeleteField].
func (t *Tx) DeleteField(ctx context.Context, uri string, opts ...WriteOption) error {
	return t.ops().deleteField(ctx, uri, opts)
}

// Link creates an edge inside the transaction. See [Store.Link].
func (t *Tx) Link(ctx context.Context, src, edge, dst string, opts ...LinkOption) error {
	return t.ops().link(ctx, src, edge, dst, opts)
}

// Unlink removes an edge inside the transaction. See [Store.Unlink].
func (t *Tx) Unlink(ctx context.Context, src, edge, dst string) error {
	return t.ops().unlink(ctx, src, edge, dst)
}

// Neighbors lists outbound links inside the transaction. See [Store.Neighbors].
func (t *Tx) Neighbors(ctx context.Context, src, edge string, opts ...ListOption) (Page[Link], error) {
	return t.ops().neighbors(ctx, src, edge, opts)
}

// Backlinks lists inbound links inside the transaction. The owner schema of
// schemaEdge must be in the transaction namespace. See [Store.Backlinks].
func (t *Tx) Backlinks(ctx context.Context, dst, schemaEdge string, opts ...ListOption) (Page[Link], error) {
	return t.ops().backlinks(ctx, dst, schemaEdge, opts)
}

// Walk traverses edges inside the transaction. See [Store.Walk].
func (t *Tx) Walk(ctx context.Context, src, edge string, opts ...WalkOption) ([]WalkNode, error) {
	return t.ops().walk(ctx, src, edge, opts)
}

var (
	_ Session = (*Store)(nil)
	_ Session = (*Tx)(nil)
)

// --- Session verbs shared by Store and Tx ---

// ops validates the [Session] verbs and runs them on one driver. The ops of a
// [Tx] are scoped to the namespace of the transaction.
type ops struct {
	drv    Driver
	ns     string
	scoped bool
}

// inScope rejects u when it is outside the namespace of a transaction.
func (o ops) inScope(u URI) error {
	if !o.scoped || u.NS() == o.ns {
		return nil
	}

	return &Error{
		Code:    CodeCrossNamespaceTx,
		Message: fmt.Sprintf("namespace %q is outside the transaction namespace %q", u.NS(), o.ns),
		URI:     u.String(),
		Err:     ErrCrossNamespaceTx,
	}
}

func (o ops) get(ctx context.Context, uri string, opts []GetOption) (Record, error) {
	u, err := o.recordURI(uri)
	if err != nil {
		return Record{}, err
	}

	var g GetOptions
	for _, opt := range opts {
		if opt != nil {
			opt.applyGet(&g)
		}
	}
	for _, edge := range g.Expand {
		if err := checkEdgeName(edge); err != nil {
			return Record{}, err
		}
	}

	return o.drv.GetRecord(ctx, u, g)
}

func (o ops) getMany(ctx context.Context, uris []string, opts []GetOption) (map[string]Record, error) {
	out := make(map[string]Record, len(uris))
	if len(uris) == 0 {
		return out, nil
	}

	var g GetOptions
	for _, opt := range opts {
		if opt != nil {
			opt.applyGet(&g)
		}
	}
	for _, edge := range g.Expand {
		if err := checkEdgeName(edge); err != nil {
			return nil, err
		}
	}

	byNS := make(map[string][]URI)
	var nsOrder []string
	seen := make(map[URI]bool, len(uris))
	for _, raw := range uris {
		u, err := o.recordURI(raw)
		if err != nil {
			return nil, err
		}
		if seen[u] {
			continue
		}
		seen[u] = true
		ns := u.NS()
		if _, exists := byNS[ns]; !exists {
			nsOrder = append(nsOrder, ns)
		}
		byNS[ns] = append(byNS[ns], u)
	}

	if bg, ok := o.drv.(BatchGetDriver); ok {
		for _, ns := range nsOrder {
			recs, err := bg.GetRecords(ctx, byNS[ns], g)
			if err != nil {
				return nil, err
			}
			for u, rec := range recs {
				out[u.String()] = rec
			}
		}
		return out, nil
	}

	for _, ns := range nsOrder {
		for _, u := range byNS[ns] {
			rec, err := o.drv.GetRecord(ctx, u, g)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			out[u.String()] = rec
		}
	}
	return out, nil
}

func (o ops) getField(ctx context.Context, uri string) (Value, error) {
	u, err := parseAttrURI(uri)
	if err != nil {
		return Value{}, err
	}
	if err := o.inScope(u); err != nil {
		return Value{}, err
	}
	return o.drv.GetField(ctx, u)
}

func (o ops) list(ctx context.Context, uri string, opts []ListOption) (Page[Record], error) {
	u, lo, err := o.listRequest(uri, opts)
	if err != nil {
		return Page[Record]{}, err
	}
	return o.drv.ListRecords(ctx, u, lo)
}

// listRequest checks the schema URI and the options of a list or scan.
func (o ops) listRequest(uri string, opts []ListOption) (URI, ListOptions, error) {
	u, err := parseSchemaURI(uri)
	if err != nil {
		return URI{}, ListOptions{}, err
	}
	if err = o.inScope(u); err != nil {
		return URI{}, ListOptions{}, err
	}

	lo, err := resolveList(opts)
	if err != nil {
		return URI{}, ListOptions{}, err
	}
	for _, edge := range lo.Expand {
		if err := checkEdgeName(edge); err != nil {
			return URI{}, ListOptions{}, err
		}
	}
	return u, lo, nil
}

func (o ops) put(ctx context.Context, rec Record, opts []WriteOption) (Record, error) {
	def, err := o.recordSchema(ctx, rec.URI())
	if err != nil {
		return Record{}, err
	}

	checked, err := checkPut(def, rec)
	if err != nil {
		return Record{}, err
	}
	return o.drv.PutRecord(ctx, checked, writeOptions(opts))
}

func (o ops) putMany(ctx context.Context, recs []Record) ([]Record, error) {
	if len(recs) == 0 {
		return nil, nil
	}

	type indexed struct {
		idx int
		rec Record
	}
	schemas := map[URI]SchemaDef{}
	byNS := map[string][]indexed{}
	var nsOrder []string

	for i, rec := range recs {
		u := rec.URI()
		if err := requireRecordURI(u); err != nil {
			return nil, err
		}
		if err := o.inScope(u); err != nil {
			return nil, err
		}
		su := u.SchemaURI()
		def, ok := schemas[su]
		if !ok {
			var err error
			def, err = o.drv.GetSchema(ctx, su)
			if err != nil {
				return nil, err
			}
			schemas[su] = def
		}
		checked, err := checkPut(def, rec)
		if err != nil {
			return nil, err
		}

		ns := u.NS()
		if _, exists := byNS[ns]; !exists {
			nsOrder = append(nsOrder, ns)
		}
		byNS[ns] = append(byNS[ns], indexed{idx: i, rec: checked})
	}

	out := make([]Record, len(recs))
	if bw, ok := o.drv.(BatchWriteDriver); ok {
		for _, ns := range nsOrder {
			group := byNS[ns]
			batch := make([]Record, len(group))
			for i, item := range group {
				batch[i] = item.rec
			}
			saved, err := bw.PutRecords(ctx, batch)
			if err != nil {
				return nil, err
			}
			for i, item := range group {
				out[item.idx] = saved[i]
			}
		}
		return out, nil
	}

	for _, ns := range nsOrder {
		for _, item := range byNS[ns] {
			saved, err := o.drv.PutRecord(ctx, item.rec, WriteOptions{})
			if err != nil {
				return nil, err
			}
			out[item.idx] = saved
		}
	}
	return out, nil
}

func (o ops) patch(ctx context.Context, rec Record, opts []WriteOption) (Record, error) {
	def, err := o.recordSchema(ctx, rec.URI())
	if err != nil {
		return Record{}, err
	}

	checked, err := checkPatch(def, rec)
	if err != nil {
		return Record{}, err
	}
	return o.drv.PatchRecord(ctx, checked, writeOptions(opts))
}

func (o ops) delete(ctx context.Context, uri string, opts []WriteOption) error {
	u, err := o.recordURI(uri)
	if err != nil {
		return err
	}
	if err := o.checkDelete(ctx, u); err != nil {
		return err
	}
	return o.drv.DeleteRecord(ctx, u, writeOptions(opts))
}

func (o ops) deleteMany(ctx context.Context, uris []string) error {
	if len(uris) == 0 {
		return nil
	}

	byNS := map[string][]URI{}
	var nsOrder []string
	seen := make(map[URI]bool, len(uris))
	for _, raw := range uris {
		u, err := o.recordURI(raw)
		if err != nil {
			return err
		}
		if seen[u] {
			continue
		}
		seen[u] = true
		if su := u.SchemaURI(); !seen[su] {
			seen[su] = true
			if err := o.checkDelete(ctx, u); err != nil {
				return err
			}
		}
		ns := u.NS()
		if _, exists := byNS[ns]; !exists {
			nsOrder = append(nsOrder, ns)
		}
		byNS[ns] = append(byNS[ns], u)
	}

	if bw, ok := o.drv.(BatchWriteDriver); ok {
		for _, ns := range nsOrder {
			if err := bw.DeleteRecords(ctx, byNS[ns]); err != nil {
				return err
			}
		}
		return nil
	}

	for _, ns := range nsOrder {
		for _, u := range byNS[ns] {
			err := o.drv.DeleteRecord(ctx, u, WriteOptions{})
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (o ops) deleteField(ctx context.Context, uri string, opts []WriteOption) error {
	u, err := parseAttrURI(uri)
	if err != nil {
		return err
	}

	def, err := o.recordSchema(ctx, u.RecordURI())
	if err != nil {
		return err
	}
	if err := rejectLog(def, u.RecordURI()); err != nil {
		return err
	}
	if problem := checkUnset(def, u.Attr()); problem != "" {
		return schemaViolation(u.RecordURI(), []string{problem})
	}

	return o.drv.DeleteField(ctx, u, writeOptions(opts))
}

func (o ops) link(ctx context.Context, src, edge, dst string, opts []LinkOption) error {
	su, du, err := o.edgeEnds(src, dst)
	if err != nil {
		return err
	}

	e, err := o.manyEdge(ctx, su, edge)
	if err != nil {
		return err
	}
	if err = checkLinkTarget(su, edge, e, du); err != nil {
		return err
	}

	var lo LinkOptions
	for _, opt := range opts {
		if opt != nil {
			opt.applyLink(&lo)
		}
	}
	props, err := linkProps(lo.Props)
	if err != nil {
		return err
	}

	return o.drv.Link(ctx, su, edge, du, props)
}

func (o ops) unlink(ctx context.Context, src, edge, dst string) error {
	su, du, err := o.edgeEnds(src, dst)
	if err != nil {
		return err
	}
	if _, err := o.manyEdge(ctx, su, edge); err != nil {
		return err
	}
	return o.drv.Unlink(ctx, su, edge, du)
}

func (o ops) neighbors(ctx context.Context, src, edge string, opts []ListOption) (Page[Link], error) {
	u, err := o.recordURI(src)
	if err != nil {
		return Page[Link]{}, err
	}
	if err = checkEdgeName(edge); err != nil {
		return Page[Link]{}, err
	}

	lo, err := resolveLinkList(opts)
	if err != nil {
		return Page[Link]{}, err
	}
	return o.drv.Neighbors(ctx, u, edge, lo)
}

func (o ops) backlinks(ctx context.Context, dst, schemaEdge string, opts []ListOption) (Page[Link], error) {
	du, err := parseRecordURI(dst)
	if err != nil {
		return Page[Link]{}, err
	}

	owner, edge, err := parseSchemaEdge(du, schemaEdge)
	if err != nil {
		return Page[Link]{}, err
	}
	if err = o.inScope(owner); err != nil {
		return Page[Link]{}, err
	}

	lo, err := resolveLinkList(opts)
	if err != nil {
		return Page[Link]{}, err
	}
	return o.drv.Backlinks(ctx, du, owner, edge, lo)
}

// defaultWalkDepth caps [Store.Walk] when [MaxDepth] is omitted or <= 0.
const defaultWalkDepth = 16

func (o ops) walk(ctx context.Context, src, edge string, opts []WalkOption) ([]WalkNode, error) {
	u, err := o.recordURI(src)
	if err != nil {
		return nil, err
	}
	if err := checkEdgeName(edge); err != nil {
		return nil, err
	}

	var wo WalkOptions
	for _, opt := range opts {
		if opt != nil {
			opt.applyWalk(&wo)
		}
	}
	if wo.MaxDepth <= 0 {
		wo.MaxDepth = defaultWalkDepth
	}

	if wd, ok := o.drv.(WalkDriver); ok {
		return wd.Walk(ctx, u, edge, wo)
	}
	return walkBFS(ctx, o.drv, u, edge, wo.MaxDepth)
}

// recordURI parses a record URI and checks that it is in scope.
func (o ops) recordURI(raw string) (URI, error) {
	u, err := parseRecordURI(raw)
	if err != nil {
		return URI{}, err
	}
	if err := o.inScope(u); err != nil {
		return URI{}, err
	}
	return u, nil
}

// recordSchema checks the record URI u and loads the schema of u.
func (o ops) recordSchema(ctx context.Context, u URI) (SchemaDef, error) {
	if err := requireRecordURI(u); err != nil {
		return SchemaDef{}, err
	}
	if err := o.inScope(u); err != nil {
		return SchemaDef{}, err
	}
	return o.drv.GetSchema(ctx, u.SchemaURI())
}

// edgeEnds parses the record URIs of an edge and checks that src is in scope.
// dst may be in another namespace through a polymorphic edge.
func (o ops) edgeEnds(src, dst string) (URI, URI, error) {
	su, err := o.recordURI(src)
	if err != nil {
		return URI{}, URI{}, err
	}

	du, err := parseRecordURI(dst)
	if err != nil {
		return URI{}, URI{}, err
	}
	return su, du, nil
}

// manyEdge returns the [Many] edge named edge on the schema of src.
func (o ops) manyEdge(ctx context.Context, src URI, edge string) (EdgeDef, error) {
	def, err := o.recordSchema(ctx, src)
	if err != nil {
		return EdgeDef{}, err
	}

	e, ok := def.Edge(edge)
	if !ok {
		problem := fmt.Sprintf("edge %q is not declared on schema %q", edge, src.Schema())
		return EdgeDef{}, schemaViolation(src, []string{problem})
	}
	if e.Cardinality() != Many {
		problem := fmt.Sprintf("edge %q is a single edge: set it as an attribute with Put or Patch", edge)
		return EdgeDef{}, schemaViolation(src, []string{problem})
	}
	return e, nil
}

// --- Walk fallback ---

// walkBFS runs a cycle-safe breadth-first search from src along edge. It
// expands only the records of src's schema.
func walkBFS(ctx context.Context, drv Driver, src URI, edge string, maxDepth int) ([]WalkNode, error) {
	seen := map[URI]bool{src: true}
	frontier := []URI{src}

	var nodes []WalkNode
	for depth := 1; depth <= maxDepth && len(frontier) > 0; depth++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		var next []URI
		for _, u := range frontier {
			dsts, err := allNeighbors(ctx, drv, u, edge)
			if err != nil {
				return nil, err
			}

			for _, dst := range dsts {
				if seen[dst] {
					continue
				}
				seen[dst] = true

				node, err := NewWalkNode(dst, depth)
				if err != nil {
					return nil, err
				}
				nodes = append(nodes, node)

				if dst.SchemaURI() == src.SchemaURI() {
					next = append(next, dst)
				}
			}
		}
		frontier = next
	}

	slices.SortFunc(nodes, func(a, b WalkNode) int {
		return cmp.Or(
			cmp.Compare(a.Depth(), b.Depth()),
			cmp.Compare(a.URI().String(), b.URI().String()),
		)
	})
	return nodes, nil
}

// allNeighbors reads every page of [Driver.Neighbors] for src along edge.
func allNeighbors(ctx context.Context, drv Driver, src URI, edge string) ([]URI, error) {
	var out []URI

	offset := 0
	for {
		page, err := drv.Neighbors(ctx, src, edge, ListOptions{Offset: offset})
		if err != nil {
			return nil, err
		}
		for l := range page.All() {
			out = append(out, l.Dst())
		}

		next := page.NextOffset()
		lastPage := page.Len() == 0 || next <= offset
		if lastPage {
			return out, nil
		}
		offset = next
	}
}

// --- Request validation ---

func parseRecordURI(raw string) (URI, error) {
	u, err := ParseURI(raw)
	if err != nil {
		return URI{}, err
	}
	if err := requireRecordURI(u); err != nil {
		return URI{}, err
	}
	return u, nil
}

func parseAttrURI(raw string) (URI, error) {
	u, err := ParseURI(raw)
	if err != nil {
		return URI{}, err
	}

	isAttr := u.Depth() == 3 && u.Attr() != ""
	if !isAttr {
		return URI{}, invalidArg(ErrInvalidURI, raw, "invalid URI: want an attribute URI xdb://[ns]/schema/id#attr")
	}
	return u, nil
}

func parseSchemaURI(raw string) (URI, error) {
	u, err := ParseURI(raw)
	if err != nil {
		return URI{}, err
	}

	isSchema := u.Depth() == 2 && u.Attr() == ""
	if !isSchema {
		return URI{}, invalidArg(ErrInvalidURI, raw, "invalid URI: want a schema URI xdb://[ns]/schema")
	}
	return u, nil
}

// validateNS accepts "" for the default namespace or a valid name.
func validateNS(ns string) error {
	if ns == "" || validName(ns) {
		return nil
	}
	return invalidArg(ErrInvalidArgument, "", "invalid namespace %q", ns)
}

func checkEdgeName(edge string) error {
	if validName(edge) {
		return nil
	}
	return invalidArg(ErrInvalidArgument, "", "invalid edge name %q", edge)
}

// parseSchemaEdge parses "schema.edge" in the namespace of dst, or
// "ns/schema.edge" in namespace ns ("" for the default namespace).
func parseSchemaEdge(dst URI, raw string) (URI, string, error) {
	invalid := invalidArg(
		ErrInvalidArgument,
		"",
		"invalid schema edge %q: want schema.edge or ns/schema.edge",
		raw,
	)

	ns := dst.NS()
	rest := raw
	if before, after, qualified := strings.Cut(raw, "/"); qualified {
		ns = before
		rest = after
	}

	schema, edge, ok := strings.Cut(rest, ".")
	if !ok || schema == "" || !isSQLName(edge) {
		return URI{}, "", invalid
	}

	owner, err := NewURI(ns, schema, "")
	if err != nil {
		return URI{}, "", invalid
	}
	return owner, edge, nil
}

// resolveList applies opts, then parses every [FilterJSON] and AND-combines
// it with the [Filter] options into ListOptions.Filter.
func resolveList(opts []ListOption) (ListOptions, error) {
	var lo ListOptions
	for _, opt := range opts {
		if opt != nil {
			opt.applyList(&lo)
		}
	}

	if lo.Offset < 0 {
		return ListOptions{}, invalidArg(ErrInvalidArgument, "", "offset %d must not be negative", lo.Offset)
	}

	if lo.After != "" && lo.Offset != 0 {
		return ListOptions{}, invalidArg(ErrInvalidArgument, "", "after and offset cannot be combined")
	}

	filter, err := resolveFilter(lo.Filter, lo.rawFilters)
	if err != nil {
		return ListOptions{}, err
	}
	lo.Filter = filter
	lo.rawFilters = nil
	return lo, nil
}

// resolveLinkList is [resolveList] for links, which page by offset only.
func resolveLinkList(opts []ListOption) (ListOptions, error) {
	lo, err := resolveList(opts)
	if err != nil {
		return ListOptions{}, err
	}
	if lo.After != "" {
		return ListOptions{}, invalidArg(ErrInvalidArgument, "", "links do not support after: page them with offset")
	}
	return lo, nil
}

// resolveFilter parses raws and AND-combines them with filter. It returns nil
// when there is no filter.
func resolveFilter(filter *Filter, raws []json.RawMessage) (*Filter, error) {
	filters := make([]Filter, 0, len(raws)+1)
	if filter != nil {
		filters = append(filters, *filter)
	}
	for _, raw := range raws {
		f, err := ParseFilter(raw)
		if err != nil {
			return nil, err
		}
		filters = append(filters, f)
	}

	for _, f := range filters {
		if err := f.Err(); err != nil {
			return nil, filterError(err)
		}
		if err := checkFilterPaths(f); err != nil {
			return nil, err
		}
	}

	switch len(filters) {
	case 0:
		return nil, nil
	case 1:
		return &filters[0], nil
	default:
		combined := And(filters...)
		return &combined, nil
	}
}

// filterError makes err of a constructed [Filter] match [ErrInvalidFilter].
func filterError(err error) error {
	if errors.Is(err, ErrInvalidFilter) {
		return err
	}

	return &Error{
		Code:    CodeInvalidArgument,
		Message: "invalid filter: " + err.Error(),
		Err:     errors.Join(ErrInvalidFilter, err),
	}
}

func writeOptions(opts []WriteOption) WriteOptions {
	var w WriteOptions
	for _, opt := range opts {
		if opt != nil {
			opt.applyWrite(&w)
		}
	}
	return w
}

func linkProps(pairs []AttrPair) ([]AttrValue, error) {
	props := make([]AttrValue, 0, len(pairs))
	for _, p := range pairs {
		av, err := p.attrValue()
		if err != nil {
			return nil, err
		}
		props = append(props, av)
	}

	// attrMap rejects duplicate names.
	if _, err := attrMap(props); err != nil {
		return nil, err
	}
	return props, nil
}

// checkLinkTarget checks dst against the target of the [Many] edge e.
func checkLinkTarget(src URI, edge string, e EdgeDef, dst URI) error {
	if e.Target() == "*" {
		return nil
	}

	if dst.Schema() != e.Target() {
		problem := fmt.Sprintf("edge %q targets schema %q, not %q", edge, e.Target(), dst.Schema())
		return schemaViolation(src, []string{problem})
	}

	if dst.NS() != src.NS() {
		problem := fmt.Sprintf(
			"edge %q cannot link to namespace %q: only a polymorphic (*) edge can cross namespaces",
			edge,
			dst.NS(),
		)
		return schemaViolation(src, []string{problem})
	}
	return nil
}

func unsupportedOp(op string) error {
	return &Error{
		Code:    CodeUnsupported,
		Message: op + " are not supported by the driver",
		Err:     ErrUnsupported,
	}
}

// --- Schema enforcement on writes ---

// checkPut checks a full write of rec against def. It applies the field
// defaults and clears the stamped metadata of rec.
func checkPut(def SchemaDef, rec Record) (Record, error) {
	if err := rejectLog(def, rec.URI()); err != nil {
		return Record{}, err
	}

	rec, err := withDefaults(def, rec)
	if err != nil {
		return Record{}, err
	}

	problems := checkAttrs(def, rec, false)
	problems = append(problems, missingRequired(def, rec)...)
	if len(problems) > 0 {
		return Record{}, schemaViolation(rec.URI(), problems)
	}
	return rec.WithMeta(0, time.Time{})
}

// checkPatch checks a partial write of rec against def and clears the stamped
// metadata of rec.
func checkPatch(def SchemaDef, rec Record) (Record, error) {
	if err := rejectLog(def, rec.URI()); err != nil {
		return Record{}, err
	}

	problems := checkAttrs(def, rec, true)
	if len(problems) > 0 {
		return Record{}, schemaViolation(rec.URI(), problems)
	}
	return rec.WithMeta(0, time.Time{})
}

// withDefaults sets each field with a [Default] that rec omits or holds as null.
func withDefaults(def SchemaDef, rec Record) (Record, error) {
	for name, f := range def.Fields() {
		if f.Default().IsNull() || hasValue(rec, name) {
			continue
		}

		var err error
		rec, err = rec.With(name, f.Default())
		if err != nil {
			return Record{}, err
		}
	}
	return rec, nil
}

func checkAttrs(def SchemaDef, rec Record, patch bool) []string {
	var problems []string
	for name, v := range rec.Attrs() {
		if problem := checkAttr(def, name, v, patch); problem != "" {
			problems = append(problems, problem)
		}
	}
	return problems
}

// checkAttr returns the problem with attribute name set to v, or "". A patch
// unsets an attribute with a null v.
func checkAttr(def SchemaDef, name string, v Value, patch bool) string {
	f, isField := def.Field(name)
	e, isEdge := def.Edge(name)

	switch {
	case isEdge && e.Cardinality() != Single:
		return fmt.Sprintf("edge %q is a many edge: use Link and Unlink", name)
	case !isField && !isEdge && def.Mode() != ModeKV:
		return fmt.Sprintf("attribute %q is not declared on %s schema %q", name, def.Mode(), def.URI().Schema())
	case !isField && !isEdge:
		return ""
	case v.IsNull() && patch:
		return checkUnset(def, name)
	case v.IsNull():
		return ""
	case isField && v.Kind() != f.Kind():
		return fmt.Sprintf("field %q is %s, want %s", name, v.Kind(), f.Kind())
	case isField:
		return ""
	}

	id, err := v.AsString()
	if err != nil {
		return fmt.Sprintf("single edge %q is %s, want a record ID string", name, v.Kind())
	}
	if !validID(id) {
		return fmt.Sprintf("single edge %q has an invalid record ID %q", name, id)
	}
	return ""
}

// checkUnset returns the problem with removing attribute name, or "".
func checkUnset(def SchemaDef, name string) string {
	if f, ok := def.Field(name); ok && f.Required() {
		return fmt.Sprintf("field %q is required and cannot be unset", name)
	}
	if e, ok := def.Edge(name); ok && e.Required() {
		return fmt.Sprintf("edge %q is required and cannot be unset", name)
	}
	return ""
}

// missingRequired reports each [Required] field and [Single] edge that rec
// omits or holds as null.
func missingRequired(def SchemaDef, rec Record) []string {
	var problems []string
	for name, f := range def.Fields() {
		if f.Required() && !hasValue(rec, name) {
			problems = append(problems, fmt.Sprintf("required field %q is missing", name))
		}
	}
	for name, e := range def.Edges() {
		if e.Required() && !hasValue(rec, name) {
			problems = append(problems, fmt.Sprintf("required edge %q is missing", name))
		}
	}
	return problems
}

func hasValue(rec Record, name string) bool {
	v, ok := rec.Get(name)
	return ok && !v.IsNull()
}

func schemaViolation(u URI, problems []string) error {
	return &Error{
		Code:    CodeSchemaViolation,
		Message: strings.Join(problems, "; "),
		URI:     u.String(),
		Err:     ErrSchemaViolation,
	}
}

// --- Typed operation options (concrete types, no option functions) ---

// GetOptions holds resolved options for [Store.Get].
type GetOptions struct {
	Expand []string
}

// GetOption configures [Store.Get].
type GetOption interface{ applyGet(*GetOptions) }

// Expand hydrates the named [Single] edges alongside the record(s).
// It can be passed to [Store.Get], [Store.GetMany], and [Store.List].
type Expand []string

func (e Expand) applyGet(g *GetOptions)   { g.Expand = append(g.Expand, e...) }
func (e Expand) applyList(l *ListOptions) { l.Expand = append(l.Expand, e...) }

// WriteOptions holds resolved options for [Store.Put], [Store.Patch], and [Store.Delete].
type WriteOptions struct {
	IfVersion *int64
}

// WriteOption configures write operations.
type WriteOption interface{ applyWrite(*WriteOptions) }

// IfVersion enforces optimistic concurrency, returning [ErrConflict] if the
// stored version does not match.
type IfVersion int64

func (v IfVersion) applyWrite(w *WriteOptions) {
	n := int64(v)
	w.IfVersion = &n
}

// ListOptions holds resolved options for [Store.List], [Store.Scan],
// [Store.Neighbors], and [Store.Backlinks]. Drivers receive only the resolved Filter (all [FilterJSON]
// options are parsed and AND-combined by [Store] beforehand).
type ListOptions struct {
	Filter         *Filter
	OrderBy        []string
	Limit          int // <= 0 means store default
	Offset         int
	After          string   // cursor of ListRecords; never set with Offset
	SkipTotal      bool     // set by Scan: the driver may leave Page.Total at 0
	IncludeRecords bool     // hydrates Link.Record on Neighbors/Backlinks
	Expand         []string // hydrates named Single edges on List
	rawFilters     []json.RawMessage
}

// ListOption configures list and neighbor queries.
type ListOption interface{ applyList(*ListOptions) }

// OrderBy sorts results by field names; prefix with "-" for descending.
type OrderBy []string

func (o OrderBy) applyList(l *ListOptions) { l.OrderBy = append(l.OrderBy, o...) }

// Limit caps the number of items returned in one page (<= 0 uses default).
type Limit int

func (n Limit) applyList(l *ListOptions) { l.Limit = int(n) }

// Offset skips the first n matching items.
type Offset int

func (n Offset) applyList(l *ListOptions) { l.Offset = int(n) }

// After continues [Store.List] or [Store.Scan] after the last item of an
// earlier page, given its [Page.NextCursor]. Pass the same [OrderBy] and
// filters as for that page. Unlike [Offset], it does not read the skipped
// items, and writes between two pages do not shift the next one.
//
// A malformed cursor, a cursor of another [OrderBy], and a combination with
// [Offset] return [ErrInvalidArgument]. An empty After starts at the first
// item.
type After string

func (c After) applyList(l *ListOptions) { l.After = string(c) }

// IncludeRecordsFlag hydrates [Link.Record] on [Store.Neighbors] and [Store.Backlinks].
type IncludeRecordsFlag struct{}

func (IncludeRecordsFlag) applyList(l *ListOptions) { l.IncludeRecords = true }

// IncludeRecords requests full linked records on [Store.Neighbors] and [Store.Backlinks].
var IncludeRecords IncludeRecordsFlag

// LinkOptions holds resolved options for [Store.Link].
type LinkOptions struct {
	Props []AttrPair
}

// LinkOption configures [Store.Link].
type LinkOption interface{ applyLink(*LinkOptions) }

// Props attaches optional immutable properties to an edge.
type Props []AttrPair

func (p Props) applyLink(l *LinkOptions) { l.Props = append(l.Props, p...) }

// WalkOptions holds resolved options for [Store.Walk].
type WalkOptions struct {
	MaxDepth int // <= 0 uses default cap (16)
}

// WalkOption configures [Store.Walk].
type WalkOption interface{ applyWalk(*WalkOptions) }

// MaxDepth bounds the hop count of [Store.Walk] (<= 0 uses default cap).
type MaxDepth int

func (n MaxDepth) applyWalk(w *WalkOptions) { w.MaxDepth = int(n) }
