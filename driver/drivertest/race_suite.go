package drivertest

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/xdb-dev/xdb"
)

// raceWorkers is the number of goroutines in each concurrency case.
const raceWorkers = 16

// raceTimeout bounds each concurrency case, so that a deadlock fails the
// test instead of hanging it.
const raceTimeout = 30 * time.Second

// testConcurrency covers concurrent writers on one record: a conditional
// write has exactly one winner, and the losers fail with a clean error.
func (h *harness) testConcurrency(t *testing.T) {
	t.Run("ConcurrentCreateCAS", h.testConcurrentCreateCAS)
	t.Run("ConcurrentPatchCAS", h.testConcurrentPatchCAS)
	t.Run("ConcurrentLinks", h.testConcurrentLinks)
}

func (h *harness) testConcurrentCreateCAS(t *testing.T) {
	e := h.open(t)
	e.define(t, articlesSchema())
	uri := recordURI("articles", "race")

	errs := race(t, raceWorkers, func(i int) error {
		rec, err := xdb.NewRecord(uri, xdb.Attr("title", writerName(i)))
		if err != nil {
			return err
		}
		_, err = e.store.Put(e.ctx, rec, xdb.IfVersion(0))
		return err
	})
	winner := requireOneWinner(t, errs, xdb.ErrConflict, xdb.ErrAlreadyExists)

	got := e.get(t, uri)
	requireEqual(t, got.Version(), int64(1), "version after racing creates")
	requireAttr(t, got, "title", xdb.StringVal(writerName(winner)))
}

func (h *harness) testConcurrentPatchCAS(t *testing.T) {
	e := h.open(t)
	e.define(t, articlesSchema())
	uri := recordURI("articles", "race")
	first := e.put(t, uri, xdb.Attr("title", "v1"))
	requireEqual(t, first.Version(), int64(1), "version before racing patches")

	errs := race(t, raceWorkers, func(i int) error {
		rec, err := xdb.NewRecord(uri, xdb.Attr("body", writerName(i)))
		if err != nil {
			return err
		}
		_, err = e.store.Patch(e.ctx, rec, xdb.IfVersion(1))
		return err
	})
	winner := requireOneWinner(t, errs, xdb.ErrConflict)

	got := e.get(t, uri)
	requireEqual(t, got.Version(), int64(2), "version after racing patches")
	requireAttr(t, got, "body", xdb.StringVal(writerName(winner)))
}

func (h *harness) testConcurrentLinks(t *testing.T) {
	e := h.open(t)
	e.define(t, tasksSchema())
	src := recordURI("tasks", "src")
	e.put(t, src, xdb.Attr("title", "source"))

	targets := make([]string, raceWorkers)
	for i := range targets {
		targets[i] = recordURI("tasks", fmt.Sprintf("t-%02d", i))
		e.put(t, targets[i], xdb.Attr("title", writerName(i)))
	}

	errs := race(t, raceWorkers, func(i int) error {
		return e.store.Link(e.ctx, src, "blocks", targets[i])
	})
	for i, err := range errs {
		requireNoError(t, err, "Link(%s blocks %s)", src, targets[i])
	}

	page := e.neighbors(t, src, "blocks", xdb.Limit(2*raceWorkers))
	requireStrings(t, linkDsts(page), sortStrings(targets), "Neighbors after racing links")
}

// race runs fn in n goroutines that start together, and returns the error of
// each. It fails t when the goroutines do not finish within raceTimeout.
func race(t *testing.T, n int, fn func(i int) error) []error {
	t.Helper()

	errs := make([]error, n)
	start := make(chan struct{})

	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			errs[i] = fn(i)
		})
	}
	close(start)

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return errs
	case <-time.After(raceTimeout):
		t.Fatalf("%d concurrent writers did not finish within %v", n, raceTimeout)
		return nil
	}
}

// requireOneWinner checks that exactly one error of errs is nil and that
// every other error matches one of allowed. It returns the index of the
// winner.
func requireOneWinner(t *testing.T, errs []error, allowed ...error) int {
	t.Helper()

	winner := -1
	wins := 0
	for i, err := range errs {
		if err == nil {
			winner = i
			wins++
			continue
		}

		clean := false
		for _, target := range allowed {
			if errors.Is(err, target) {
				clean = true
				break
			}
		}
		if !clean {
			t.Errorf("writer %d: error = %v, want one of %v", i, err, allowed)
		}
	}

	requireEqual(t, wins, 1, "successful writers")
	return winner
}

func writerName(i int) string {
	return fmt.Sprintf("writer %d", i)
}
