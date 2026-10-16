package utils_test

import (
	"errors"
	"log"
	"os"
	"strings"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/utils"
)

// TestGuardTurnsAPanicIntoAnError is the whole reason this helper exists.
//
// The background goroutines run outside fiber's recover middleware, so a panic
// in one of them does not fail a request — it takes the process down, and the
// orchestrator restarts it into the same input and the same panic. What has to
// hold is that the panic comes back as an error the caller can classify, rather
// than unwinding through it.
func TestGuardTurnsAPanicIntoAnError(t *testing.T) {
	var logged strings.Builder
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	err := utils.Guard("queue: applying a result", func() error {
		panic("the row had no id")
	})

	if err == nil {
		t.Fatal("a panic came back as no error, so the caller would treat it as success")
	}
	if !strings.Contains(err.Error(), "queue: applying a result") {
		t.Errorf("err = %q, want it to name the loop that panicked", err)
	}
	if !strings.Contains(err.Error(), "the row had no id") {
		t.Errorf("err = %q, want it to carry the panic value", err)
	}

	// The stack is the only thing that says where it happened, and it is the one
	// part of this that the error deliberately does not carry.
	if !strings.Contains(logged.String(), "goroutine") {
		t.Errorf("the panic was logged with no stack: %q", logged.String())
	}
	if !strings.Contains(logged.String(), "queue: applying a result") {
		t.Errorf("the log does not name the loop: %q", logged.String())
	}
}

// TestGuardPassesAnOrdinaryResultThrough checks that the guard is transparent
// when nothing panics — otherwise every caller would have to care whether its
// error was real.
func TestGuardPassesAnOrdinaryResultThrough(t *testing.T) {
	sentinel := errors.New("the database is on fire")

	tests := []struct {
		name    string
		fn      func() error
		wantErr error
	}{
		{name: "a failure is returned unchanged", fn: func() error { return sentinel }, wantErr: sentinel},
		{name: "a success stays a success", fn: func() error { return nil }},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := utils.Guard("a loop", test.fn)

			// The sentinel itself, not merely "some error": a guard that wrapped
			// or replaced it would break the errors.Is checks every caller makes
			// on the way out.
			if !errors.Is(err, test.wantErr) {
				t.Errorf("Guard = %v, want %v", err, test.wantErr)
			}
		})
	}
}

// TestGuardSurvivesRepeatedPanics covers the loop it is actually used in: the
// same guard called on every message, every sweep, every refresh.
func TestGuardSurvivesRepeatedPanics(t *testing.T) {
	log.SetOutput(&strings.Builder{})
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	for i := range 3 {
		if err := utils.Guard("a loop", func() error { panic("again") }); err == nil {
			t.Fatalf("panic %d came back as no error", i)
		}
	}

	// And the recovery still works after the loop above — a guard that only
	// recovered the first time would be a worse bug than not having one.
	if err := utils.Guard("a loop", func() error { return nil }); err != nil {
		t.Errorf("after recovering, Guard = %v, want nil", err)
	}
}
