package models

import (
	"sync"
	"testing"

	"gorm.io/gorm/schema"
)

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
}
