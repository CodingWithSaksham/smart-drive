package repository

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// The decision rankAndDedupeMatches makes is which sighting of a user becomes
// the match, and it is the only part of ReplaceMatches that can be exercised
// without a database. The order of the result is not a promise the contract
// makes, so these fix it on the value the consumer can see — the distance.

func TestRankAndDedupeMatchesKeepsTheBestDistanceOfARepeatedUser(t *testing.T) {
	user := uuid.New()

	kept := rankAndDedupeMatches([]Match{
		{UserID: user, Distance: 0.9},
		{UserID: user, Distance: 0.2},
	})

	if len(kept) != 1 {
		t.Fatalf("kept %d sightings of one user, want 1: %+v", len(kept), kept)
	}
	if kept[0].Distance != 0.2 {
		t.Errorf("stored distance %v, want 0.2 — the worse sighting won because which one survives followed the list's order", kept[0].Distance)
	}
}

func TestRankAndDedupeMatchesReturnsTheSurvivorsInAscendingDistance(t *testing.T) {
	best, middle, worst := uuid.New(), uuid.New(), uuid.New()

	kept := rankAndDedupeMatches([]Match{
		{UserID: worst, Distance: 0.6},
		{UserID: best, Distance: 0.1},
		{UserID: middle, Distance: 0.4},
	})

	want := []uuid.UUID{best, middle, worst}
	if len(kept) != len(want) {
		t.Fatalf("kept %d matches, want %d: %+v", len(kept), len(want), kept)
	}
	for i, user := range want {
		if kept[i].UserID != user {
			t.Errorf("match %d is user %s, want user %s: the survivors are not ranked by ascending distance", i, kept[i].UserID, user)
		}
	}
}

func TestRankAndDedupeMatchesKeepsOneSightingPerUser(t *testing.T) {
	first, second := uuid.New(), uuid.New()

	kept := rankAndDedupeMatches([]Match{
		{UserID: second, Distance: 0.5},
		{UserID: first, Distance: 0.3},
		{UserID: second, Distance: 0.1},
		{UserID: first, Distance: 0.4},
	})

	want := []Match{
		{UserID: second, Distance: 0.1},
		{UserID: first, Distance: 0.3},
	}
	if len(kept) != len(want) {
		t.Fatalf("kept %d matches, want %d: %+v", len(kept), len(want), kept)
	}
	for i := range want {
		if kept[i] != want[i] {
			t.Errorf("match %d is %+v, want %+v", i, kept[i], want[i])
		}
	}
}

func TestRankAndDedupeMatchesLeavesTheCallersMatchesAlone(t *testing.T) {
	given := []Match{
		{UserID: uuid.New(), Distance: 0.7},
		{UserID: uuid.New(), Distance: 0.2},
	}
	before := slices.Clone(given)

	rankAndDedupeMatches(given)

	if !reflect.DeepEqual(given, before) {
		t.Errorf("the caller's matches came back reordered: got %+v, want %+v", given, before)
	}
}

func TestRankAndDedupeMatchesReturnsNothingForNoMatches(t *testing.T) {
	if kept := rankAndDedupeMatches(nil); len(kept) != 0 {
		t.Errorf("kept %d matches from no matches, want 0: %+v", len(kept), kept)
	}
}

// A result that matched nobody is a success, and the row write has to leave the
// database alone for it: Create refuses an empty slice. The nil database is the
// assertion — the call returns before it has one to touch.
func TestUpsertMatchesWritesNothingWhenNothingMatched(t *testing.T) {
	if err := upsertMatches(nil, uuid.New(), uuid.New(), nil); err != nil {
		t.Fatalf("upsertMatches with no matches: %v, want no error and no write", err)
	}
	if err := upsertMatches(nil, uuid.New(), uuid.New(), []Match{}); err != nil {
		t.Fatalf("upsertMatches with an empty list: %v, want no error and no write", err)
	}
}

// Finding 7, kept fixed: the identity of a match — the (photo_id, user_id)
// conflict target — and the row that carries it are stated once, in
// upsertMatches, and every path that writes match rows goes through it. This
// test fails the moment a second statement appears, because a second statement
// is how a change to the conflict target or to the row's fields reaches one
// match-writing path and not the other.
//
// It reads the code rather than exercising it: the invariant is about the shape
// of the code, and no database can show that a rule was written down twice.
func TestTheMatchWritePathIsStatedOnce(t *testing.T) {
	source, err := os.ReadFile("photo_face_repository.go")
	if err != nil {
		t.Fatalf("read photo_face_repository.go: %v", err)
	}
	file := string(source)

	if n := strings.Count(file, "clause.OnConflict{"); n != 1 {
		t.Errorf("photo_face_repository.go states an ON CONFLICT target %d times, want 1 — a second one is a match written by a path that does not share the first's identity for it", n)
	}

	// A row is the field-carrying literal. The empty models.PhotoFace{} handed
	// to Delete names a type and carries nothing, so it does not count — which is
	// why this subtracts rather than matching on the literal's trailing newline,
	// since that would break the day someone writes the row on one line.
	rows := strings.Count(file, "models.PhotoFace{") - strings.Count(file, "models.PhotoFace{}")
	if rows != 1 {
		t.Errorf("photo_face_repository.go builds a match row %d times, want 1 — a second one is a path whose rows can drift from the first's", rows)
	}

	// Defined once is not enough: it has to be what the writing paths call.
	if n := strings.Count(file, "upsertMatches("); n < 2 {
		t.Errorf("upsertMatches appears %d times, want its definition and at least one call — a match-writing path has stopped going through the shared upsert", n)
	}
}
