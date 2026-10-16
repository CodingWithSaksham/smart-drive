package app

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
)

// These cover the app's release: what stops when the process stops, and in what
// order. Nothing a request does reaches any of it, and the cost of getting it
// wrong is paid after the last request.
//
// They are in package app rather than app_test because the subject is App's own
// bookkeeping, and App is built by New, which wants a database, a Redis and a
// queue. newApp is the seam that builds the shell without them, and the loops
// below stand in for the three the service starts — one started by the app, one
// only tracked by it. What those loops do is internal/service's subject; what is
// asserted here is that Close cancels them, waits for each of them, and only then
// releases anything.

// TestCloseStopsTheLoopsBeforeItReleasesAnything is the ordering the pool and the
// Redis client depend on.
//
// Every loop the service runs queries through one of the two, and both are
// released by Close. A loop still running when its dependency closes fails
// whatever it was in the middle of — a delivery that had nothing wrong with it,
// a pass whose failures are logged as a broken database — so the release has to
// come after the last loop has stopped, not merely after the cancellation that
// asks it to.
func TestCloseStopsTheLoopsBeforeItReleasesAnything(t *testing.T) {
	app := newApp("0", "test", context.Background())

	var mu sync.Mutex
	var order []string
	record := func(what string) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, what)
	}

	// Both loops stop when Close cancels the app's context — the context they run
	// on or wait on — and then take a moment to finish what they were in the
	// middle of, which is what a database call does when it is cancelled: it ends
	// when the server answers, not when the context does.
	release := make(chan struct{})

	app.startLoop(func(ctx context.Context) {
		<-ctx.Done()
		<-release
		record("started loop stopped")
	})
	app.trackLoop(func() {
		<-app.loopCtx.Done()
		<-release
		record("tracked loop stopped")
	})

	app.closers = append(app.closers, func() { record("first resource released") })
	app.closers = append(app.closers, func() { record("second resource released") })

	closed := make(chan struct{})
	go func() {
		app.Close()
		close(closed)
	}()

	// The cancellation has reached both loops and neither has stopped, so a Close
	// that released anything by now would have released it under a loop that is
	// still running — the case this ordering exists to prevent, reached by
	// construction rather than by a race the test hopes to win.
	select {
	case <-closed:
		t.Fatal("Close returned while the loops it cancelled were still finishing what they were in the middle of")
	case <-time.After(50 * time.Millisecond):
	}

	// A caller that arrives while the first is still waiting — Serve's deferred
	// release behind a caller's own cleanup — waits for it rather than returning
	// into a half-released app. "Close returned" is a claim that the pool is
	// closed and the loops have stopped, and a caller that got past the guard
	// early would find that claim untrue while it held the app.
	alsoClosed := make(chan struct{})
	go func() {
		app.Close()
		close(alsoClosed)
	}()

	select {
	case <-alsoClosed:
		t.Fatal("a second Close returned while the release the first had claimed was still running")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)

	returned := func(name string, closed <-chan struct{}) {
		t.Helper()
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s Close never returned after the loops stopped", name)
		}
	}
	returned("the first", closed)
	returned("the second", alsoClosed)

	mu.Lock()
	got := slices.Clone(order)
	mu.Unlock()

	firstRelease := slices.Index(got, "first resource released")
	secondRelease := slices.Index(got, "second resource released")
	if firstRelease < 0 || secondRelease < 0 {
		t.Fatalf("a resource was never released: %v", got)
	}
	// In reverse of the order they were registered, for the reason the closers
	// were registered in the order their dependencies were opened.
	if secondRelease > firstRelease {
		t.Errorf("the closers ran in the order they were registered rather than the reverse: %v", got)
	}
	// And both loops, whichever order they happened to stop in: they are on their
	// own goroutines, so only this half of the ordering is fixed.
	for _, loop := range []string{"started loop stopped", "tracked loop stopped"} {
		index := slices.Index(got, loop)
		if index < 0 {
			t.Fatalf("%q never ran, so this test proves nothing about it: %v", loop, got)
		}
		if index > secondRelease {
			t.Errorf("a resource was released before %q had stopped: %v", loop, got)
		}
	}

	// Idempotent, which the deferred release in Serve and a caller's own cleanup
	// both rely on: the second call releases nothing a second time.
	app.Close()

	mu.Lock()
	again := slices.Clone(order)
	mu.Unlock()
	if !slices.Equal(got, again) {
		t.Errorf("a second Close ran something again: %v, want %v", again, got)
	}
}

// TestServeStopsTheLoopsWhenTheListenerNeverCameUp covers the path the app's own
// loop context exists for.
//
// Serve comes back with the listener's error, and the caller — main — has no
// reason to cancel anything: the service never served, so there is nothing it
// asked to stop. The context the loops run on belongs to the caller, so waiting
// on it there would never end, and the loops would be released under: their
// context is still alive when the pool closes.
func TestServeStopsTheLoopsWhenTheListenerNeverCameUp(t *testing.T) {
	// A port nothing can bind, so the failure comes back on the channel Serve is
	// selecting on rather than leaving this test to wait for a server that never
	// comes up.
	app := newApp("70000", "test", context.Background())
	app.Server = fiber.New()

	stopped := make(chan struct{})
	app.startLoop(func(ctx context.Context) {
		<-ctx.Done()
		close(stopped)
	})

	done := make(chan error, 1)
	go func() { done <- app.Serve(context.Background()) }()

	select {
	case err := <-done:
		if err == nil {
			t.Error("Serve returned no error for a port it could not bind")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve never returned: nothing cancelled the loop it started, so the release is waiting on a context this caller has no reason to cancel")
	}

	// Read after Serve has returned rather than concurrently with it: the loop was
	// joined before Serve came back, so a channel that is not closed here is one
	// the release did not wait for rather than one it raced.
	select {
	case <-stopped:
	default:
		t.Fatal("the loop was still running when Serve returned, and the pool behind it was released")
	}
}
