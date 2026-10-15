package service_test

import (
	"errors"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"
)

// TestPageNormalize pins the clamping that keeps a listing bounded.
//
// The repository is handed whatever this returns, and a zero limit is not "no
// limit" to a database — it is a page of nothing, or of everything, depending on
// the driver. Clamping here is what makes "unbounded" a state the query cannot
// be asked for.
func TestPageNormalize(t *testing.T) {
	tests := []struct {
		name                  string
		limit, offset         int
		wantLimit, wantOffset int
	}{
		{"an unspecified page takes the default", 0, 0, 50, 0},
		{"a negative limit takes the default", -1, 0, 50, 0},
		{"a page as asked for", 10, 5, 10, 5},
		{"a limit above the maximum is clamped", 1000, 0, 200, 0},
		{"a limit at the maximum is left alone", 200, 0, 200, 0},
		{"a negative offset names no row", 10, -5, 10, 0},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			page := service.Page{Limit: test.limit, Offset: test.offset}.Normalize(50, 200)

			if page.Limit != test.wantLimit || page.Offset != test.wantOffset {
				t.Errorf("Normalize(%d, %d) = (%d, %d), want (%d, %d)",
					test.limit, test.offset, page.Limit, page.Offset, test.wantLimit, test.wantOffset)
			}
		})
	}
}

func TestParsePage(t *testing.T) {
	tests := []struct {
		name          string
		limit, offset string
		wantErr       bool
	}{
		{name: "both absent", limit: "", offset: ""},
		{name: "both given", limit: "10", offset: "5"},
		{name: "zero is a number", limit: "0", offset: "0"},
		// A malformed value is refused rather than ignored: serving the first
		// page because "limit" arrived as "abc" hides a client bug behind a
		// response that looks fine.
		{name: "a limit that is not a number", limit: "abc", wantErr: true},
		{name: "a negative limit", limit: "-1", wantErr: true},
		{name: "an offset that is not a number", offset: "later", wantErr: true},
		{name: "a negative offset", offset: "-1", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			page, err := service.ParsePage(test.limit, test.offset)

			if test.wantErr {
				if !errors.Is(err, service.ErrInvalidPage) {
					t.Fatalf("err = %v, want ErrInvalidPage", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if page.Limit < 0 || page.Offset < 0 {
				t.Errorf("parsed %+v, want no negative value", page)
			}
		})
	}
}

// TestUploadRejectionCarriesItsReason checks that a refused upload tells the
// caller both what happened and why, without either being inferred from prose.
func TestUploadRejectionCarriesItsReason(t *testing.T) {
	rejection := &service.UploadRejection{Reason: "too_large"}

	if rejection.Error() == "" {
		t.Error("the rejection renders as nothing")
	}
	// The sentinel is what a handler maps to a status; the reason is what it
	// reports. Without the unwrap, a caller has to read the sentence.
	if !errors.Is(rejection, service.ErrUploadRejected) {
		t.Error("the rejection does not unwrap to ErrUploadRejected, so a handler cannot recognise it")
	}
}
