package models

import (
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
func TestAResultMayOvertakeTheQueuedStatus(t *testing.T) {
	tests := []struct {
		from   PhotoStatus
		to     PhotoStatus
		legal  bool
		reason string
	}{
		{PhotoStatusUploaded, PhotoStatusCompleted, true, "a result can arrive before the queued status lands"},
		{PhotoStatusUploaded, PhotoStatusQueued, true, "the ordinary path"},
		{PhotoStatusQueued, PhotoStatusCompleted, true, "the ordinary path"},
		// No job is ever published for a photo whose upload was never confirmed,
		// so a result naming one is a message about something else.
		{PhotoStatusPending, PhotoStatusCompleted, false, "nothing is published for an unconfirmed photo"},
		// Completion is terminal.
		{PhotoStatusCompleted, PhotoStatusQueued, false, "completion cannot be undone"},
		{PhotoStatusCompleted, PhotoStatusFailed, false, "completion cannot be undone"},
		{PhotoStatusFailed, PhotoStatusQueued, false, "nothing retries a failed photo"},
	}

	for _, test := range tests {
		t.Run(string(test.from)+" to "+string(test.to), func(t *testing.T) {
			if got := test.from.CanTransitionTo(test.to); got != test.legal {
				t.Errorf("%s -> %s = %v, want %v: %s", test.from, test.to, got, test.legal, test.reason)
			}
		})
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
