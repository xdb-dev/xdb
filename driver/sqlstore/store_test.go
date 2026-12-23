package sqlstore

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"

	"github.com/xdb-dev/xdb"
)

func TestInitNamespaceOncePerDB(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := env.store.conn(ctx, ""); err != nil {
				t.Errorf("conn: %v", err)
			}
		})
	}
	wg.Wait()

	if _, err := env.store.conn(ctx, "billing"); err != nil {
		t.Fatalf("conn billing: %v", err)
	}

	mainDB := env.dialect.dbs[""]
	billingDB := env.dialect.dbs["billing"]
	if got := env.dialect.initCount(mainDB); got != 1 {
		t.Errorf("main inits = %d, want 1", got)
	}
	if got := env.dialect.initCount(billingDB); got != 1 {
		t.Errorf("billing inits = %d, want 1", got)
	}
}

func TestWriteAppendsEventInOneTx(t *testing.T) {
	for _, style := range []string{"?", "$"} {
		t.Run(style, func(t *testing.T) {
			ctx := context.Background()
			env := newTestEnv(t, style)
			uri := mustURI(t, "posts/p-1")

			err := env.store.write(ctx, "", func(q execer) error {
				return env.store.appendEvent(ctx, q, xdb.EventPut, uri, 2, []byte(`{"title":"Hi"}`))
			})
			if err != nil {
				t.Fatalf("write: %v", err)
			}

			insert := "INSERT INTO _xdb_events (op, uri, version, data, ts) VALUES (?, ?, ?, ?, ?)"
			if style == "$" {
				insert = "INSERT INTO _xdb_events (op, uri, version, data, ts) VALUES ($1, $2, $3, $4, $5)"
			}
			assertLog(t, env.db.log(), []string{"BEGIN", insert, "COMMIT"})

			wantTS := any("2026-12-21T09:00:00Z")
			if style == "$" {
				wantTS = fixedNow
			}
			got := env.db.find(t, "INSERT INTO _xdb_events").args
			want := []any{"put", "posts/p-1", int64(2), `{"title":"Hi"}`, wantTS}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("args = %#v, want %#v", got, want)
			}

			if n := env.dialect.afterWriteCount(); n != 1 {
				t.Errorf("AfterWriteTx calls = %d, want 1", n)
			}
		})
	}
}

func TestEventWithoutVersionOrData(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	uri := mustURI(t, "posts/p-1")

	err := env.store.write(ctx, "", func(q execer) error {
		return env.store.appendEvent(ctx, q, xdb.EventDelete, uri, 0, nil)
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}

	args := env.db.find(t, "INSERT INTO _xdb_events").args
	if args[2] != nil || args[3] != nil {
		t.Errorf("version, data = %#v, %#v; want nil, nil", args[2], args[3])
	}
}

func TestWriteRollsBackAndClassifies(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.on("INSERT INTO _xdb_events", fakeResult{err: errFakeUnique})

	err := env.store.write(ctx, "", func(q execer) error {
		return env.store.appendEvent(ctx, q, xdb.EventPut, mustURI(t, "posts/p-1"), 1, nil)
	})
	assertErrorIs(t, err, xdb.ErrUniqueViolation)

	log := env.db.log()
	if log[len(log)-1] != "ROLLBACK" {
		t.Errorf("last statement = %q, want ROLLBACK", log[len(log)-1])
	}
	if n := env.dialect.afterWriteCount(); n != 0 {
		t.Errorf("AfterWriteTx calls = %d, want 0", n)
	}
}

func TestTxSharesOneTransaction(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	uri := mustURI(t, "posts/p-1")

	err := env.store.Tx(ctx, "", func(tx xdb.Driver) error {
		scoped := tx.(*Store)
		for range 2 {
			err := scoped.write(ctx, "", func(q execer) error {
				return scoped.appendEvent(ctx, q, xdb.EventPatch, uri, 1, nil)
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Tx: %v", err)
	}

	insert := "INSERT INTO _xdb_events (op, uri, version, data, ts) VALUES (?, ?, ?, ?, ?)"
	assertLog(t, env.db.log(), []string{"BEGIN", insert, insert, "COMMIT"})

	if n := env.dialect.afterWriteCount(); n != 1 {
		t.Errorf("AfterWriteTx calls = %d, want 1", n)
	}
}

func TestTxReadOnlySkipsAfterWrite(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")

	err := env.store.Tx(ctx, "", func(xdb.Driver) error { return nil })
	if err != nil {
		t.Fatalf("Tx: %v", err)
	}
	assertLog(t, env.db.log(), []string{"BEGIN", "COMMIT"})
	if n := env.dialect.afterWriteCount(); n != 0 {
		t.Errorf("AfterWriteTx calls = %d, want 0", n)
	}
}

func TestTxRollsBackOnError(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	boom := errors.New("boom")

	err := env.store.Tx(ctx, "", func(xdb.Driver) error { return boom })
	assertErrorIs(t, err, boom)
	assertLog(t, env.db.log(), []string{"BEGIN", "ROLLBACK"})
}

func TestTxRollsBackOnPanic(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")

	defer func() {
		if recover() == nil {
			t.Fatal("want a re-panic")
		}
		assertLog(t, env.db.log(), []string{"BEGIN", "ROLLBACK"})
	}()

	_ = env.store.Tx(ctx, "", func(xdb.Driver) error { panic("boom") })
}

func TestTxNamespaceGuards(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")

	err := env.store.Tx(ctx, "billing", func(tx xdb.Driver) error {
		scoped := tx.(*Store)

		_, err := scoped.conn(ctx, "")
		assertErrorIs(t, err, xdb.ErrCrossNamespaceTx)

		_, err = tx.GetRecord(ctx, mustURI(t, "posts/p-1"), xdb.GetOptions{})
		assertErrorIs(t, err, xdb.ErrCrossNamespaceTx)

		err = scoped.Tx(ctx, "", func(xdb.Driver) error { return nil })
		assertErrorIs(t, err, xdb.ErrCrossNamespaceTx)

		err = scoped.Tx(ctx, "billing", func(xdb.Driver) error { return nil })
		assertErrorIs(t, err, xdb.ErrUnsupported)

		if err := tx.Close(); err != nil {
			t.Errorf("Close in tx = %v, want nil", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Tx: %v", err)
	}

	assertLog(t, env.billing.log(), []string{"BEGIN", "COMMIT"})
	assertLog(t, env.db.log(), nil)
}
