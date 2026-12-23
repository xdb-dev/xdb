package sqlstore

import (
	"database/sql"
	"sync"
)

// schemaSig summarizes the state of _xdb_schemas in one namespace database.
// Any schema create, update (revision bump), or delete changes count or revSum,
// even when performed by another process.
type schemaSig struct {
	count  int64
	revSum int64
}

type nsSchemaCache struct {
	gen     uint64
	sig     schemaSig
	layouts map[string]*layout
}

// schemaCaches holds an in-memory cache of parsed [layout]s per namespace
// database. Entries are validated against the current [schemaSig] so external
// process DDL is detected immediately, and guarded by a per-DB generation so
// concurrent invalidations cannot be overwritten by stale loads.
type schemaCaches struct {
	mu   sync.RWMutex
	byDB map[*sql.DB]*nsSchemaCache
}

func newSchemaCaches() *schemaCaches {
	return &schemaCaches{
		byDB: map[*sql.DB]*nsSchemaCache{},
	}
}

func (c *schemaCaches) generation(db *sql.DB) uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.byDB == nil {
		return 0
	}
	if ns := c.byDB[db]; ns != nil {
		return ns.gen
	}
	return 0
}

func (c *schemaCaches) get(db *sql.DB, sig schemaSig, name string) (*layout, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.byDB == nil {
		return nil, false
	}
	ns := c.byDB[db]
	if ns == nil || ns.sig != sig {
		return nil, false
	}
	l, ok := ns.layouts[name]
	return l, ok
}

func (c *schemaCaches) put(db *sql.DB, gen uint64, sig schemaSig, name string, l *layout) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.byDB == nil {
		return
	}
	ns := c.byDB[db]
	if ns == nil {
		if gen != 0 {
			return
		}
		ns = &nsSchemaCache{
			sig:     sig,
			layouts: map[string]*layout{},
		}
		c.byDB[db] = ns
	}
	if ns.gen != gen {
		return
	}
	if ns.sig != sig || ns.layouts == nil {
		ns.sig = sig
		ns.layouts = map[string]*layout{}
	}
	ns.layouts[name] = l
}

func (c *schemaCaches) invalidate(db *sql.DB) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.byDB == nil {
		return
	}
	ns := c.byDB[db]
	if ns == nil {
		c.byDB[db] = &nsSchemaCache{gen: 1}
		return
	}
	ns.gen++
	ns.layouts = nil
}

func (c *schemaCaches) close() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.byDB = nil
}
