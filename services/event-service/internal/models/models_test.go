package models

import (
	"slices"
	"sync"
	"testing"

	"gorm.io/gorm/schema"
)

// TestAResultMayOvertakeTheQueuedStatus pins the lifecycle edge that makes the
// publish ordering safe.
//
// A job is published before the status that records it, so a peer that answers
// quickly finds the photo still `uploaded`. Refusing that move loses the answer
// for good: the job key is already on the row, so every redelivery is judged a
// duplicate against the ledger, and republishing produces nothing because the
// peer acknowledges a key it has already recorded. The photo would sit at
// `queued` forever with its matches discarded.
func TestTheLifecycleMatrix(t *testing.T) {
	// Every move the lifecycle allows, stated once as the destination list for
	// each state. Anything not listed is refused, so this is the whole table and
	// not a sample of it.
	//
	// Stated exhaustively rather than as a handful of interesting pairs because
	// the failure that matters here is a rule that quietly widens: a pair added
	// to CanTransitionTo — or a case that stops being reached because a guard
	// above it changed — is invisible to a table that only names seven pairs.
	// The repository enforces the same rule in SQL, and the two drifting apart is
	// how a photo ends up in a state no code path can move it out of.
	allowed := map[PhotoStatus][]PhotoStatus{
		// A photo whose upload was never confirmed has nothing published for it,
		// so `completed` here would be a result about something else.
		PhotoStatusPending: {PhotoStatusPending, PhotoStatusUploaded, PhotoStatusFailed},
		// `completed` as well as `queued`: the job is published before the status
		// that records it, so a fast peer answers while the photo still reads
		// `uploaded`. Refusing that discards the answer permanently — the job key
		// is already on the row, so every redelivery is judged a duplicate.
		PhotoStatusUploaded: {PhotoStatusUploaded, PhotoStatusQueued, PhotoStatusCompleted, PhotoStatusFailed},
		PhotoStatusQueued:   {PhotoStatusQueued, PhotoStatusCompleted, PhotoStatusFailed},
		// Terminal. Completion cannot be undone, and nothing retries a failure:
		// the reconciler sweeps photos that were never queued, not ones that ran
		// and failed.
		PhotoStatusCompleted: {PhotoStatusCompleted},
		PhotoStatusFailed:    {PhotoStatusFailed},
	}

	statuses := AllStatuses()
	if len(statuses) != len(allowed) {
		t.Fatalf("AllStatuses returns %d states but the matrix above describes %d: the two must agree or this test checks a subset", len(statuses), len(allowed))
	}

	// Every state against every state, so the refusal side is asserted as hard as
	// the permission side. A test that only checked the allowed moves would pass
	// against a CanTransitionTo that returned true for everything.
	for _, from := range statuses {
		for _, to := range statuses {
			want := slices.Contains(allowed[from], to)
			if got := from.CanTransitionTo(to); got != want {
				t.Errorf("%s -> %s = %v, want %v", from, to, got, want)
			}
		}
	}

	// A state this package does not know about is refused in both directions.
	// The status column is a string, so a row written by an older or newer
	// revision reads back as one of these — and the safe answer is to leave it
	// alone rather than to treat an unrecognised state as a movable one.
	const unknown PhotoStatus = "bogus"
	for _, known := range statuses {
		if known.CanTransitionTo(unknown) {
			t.Errorf("%s -> %q = true, want false: an unrecognised status is not a destination", known, unknown)
		}
		if unknown.CanTransitionTo(known) {
			t.Errorf("%q -> %s = true, want false: an unrecognised status is not a source", unknown, known)
		}
	}
}

// TestAllStatusesIsTheWholeLifecycleInOrder pins the list itself.
//
// The repository derives the legal predecessors of a move by iterating this and
// asking CanTransitionTo, so it is not a convenience listing — a status missing
// from it is a status whose predecessors are computed as empty, which makes the
// UPDATE's WHERE clause match nothing and the write silently do nothing.
func TestAllStatusesIsTheWholeLifecycleInOrder(t *testing.T) {
	want := []PhotoStatus{
		PhotoStatusPending,
		PhotoStatusUploaded,
		PhotoStatusQueued,
		PhotoStatusCompleted,
		PhotoStatusFailed,
	}

	got := AllStatuses()
	if !slices.Equal(got, want) {
		t.Errorf("AllStatuses() = %v, want %v", got, want)
	}

	// The slice is handed out to callers that range over it; one that appended
	// to it in place would edit the lifecycle for everyone after it.
	if &got[0] == &AllStatuses()[0] {
		t.Error("AllStatuses returns the same backing array every call, so a caller that appends to it rewrites the lifecycle")
	}
}

// TestComputedFieldsAreReadableWithoutBeingColumns pins the tag on every field
// this package computes in SQL rather than stores.
//
// The two tags look interchangeable and are not. `gorm:"-"` drops the field from
// the schema entirely, so a query that selects the value into it has nowhere to
// put it and the field stays at its zero value forever — a silent wrong answer,
// not an error. `gorm:"->"` is read-only: nothing writes the column, and a
// selected value still lands in the field.
//
// This is a schema-level assertion rather than a database test on purpose: the
// handler tests fake the repository, so nothing else in the suite exercises the
// path from a selected column to a struct field.
func TestComputedFieldsAreReadableWithoutBeingColumns(t *testing.T) {
	parsed, err := schema.Parse(&Event{}, &sync.Map{}, schema.NamingStrategy{})
	if err != nil {
		t.Fatalf("parse the events schema: %v", err)
	}

	field := parsed.LookUpField("photo_count")
	if field == nil {
		t.Fatal("photo_count is not a field of the events schema, so the alias the query selects is discarded and every event reports no photos")
	}
	if !field.Readable {
		t.Error("photo_count is not readable, so a selected value never reaches the struct")
	}
	if field.Updatable {
		t.Error("photo_count is updatable, so GORM would try to write a column that does not exist")
	}

	// Read-only is not enough on its own: `->` still creates a real column, and
	// one that nothing writes stays NULL forever. The counting query then
	// returns that column from `events.*` alongside the subquery's alias — two
	// columns of the same name, and the reported number depends on which one
	// GORM scans last.
	//
	// `IgnoreMigration` is the flag the migrator reads before adding a column,
	// and it is the only thing that keeps this one out of the table; the field
	// stays in the schema either way, which is why the readable check above
	// still has something to scan.
	if !field.IgnoreMigration {
		t.Error("photo_count is not excluded from migration, so AutoMigrate creates a column nothing writes and the counting query returns it twice")
	}
}
