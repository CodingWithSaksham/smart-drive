package utils

import (
	"fmt"
	"log"
	"runtime/debug"
)

// Guard runs fn and turns a panic into an error.
//
// The HTTP path has fiber's recover middleware, so a panic there is a 500. The
// background goroutines have nothing: the results consumer, the reconciler and
// the key refresher each run outside any recover, and each of them parses
// something that came from outside this process — a queue message, a row, a key
// document fetched over the network. A panic in one of them does not fail a
// request, it takes the whole process down, and an orchestrator restarts it into
// the same message and the same panic.
//
// It is deliberately per unit of work rather than around a whole goroutine. A
// recover at the top of the consumer would be worse than the crash it prevents:
// the goroutine would exit, and the service would go on answering /healthz while
// consuming nothing at all. Called per message, per sweep, per refresh, the loop
// survives and the work still fails the way its caller already knows how to
// handle.
//
// The panic value becomes an error so a caller can classify it — the consumer
// hands it to the same outcome logic it uses for any other failure, so a
// panicking message is redelivered and eventually dead-lettered rather than
// disappearing. name identifies the caller in the log, because a stack on its
// own does not say which loop died.
func Guard(name string, fn func() error) (err error) {
	defer func() {
		recovered := recover()
		if recovered == nil {
			return
		}
		log.Printf("%s: panic: %v\n%s", name, recovered, debug.Stack())
		err = fmt.Errorf("%s: panic: %v", name, recovered)
	}()

	return fn()
}
