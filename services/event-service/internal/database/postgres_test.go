package database

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// These tests cover NewPostgresDB without a Postgres. The call is four steps in
// a row — parse the DSN, open the pool, ping it, migrate — and only the last of
// them needs a database that understands SQL; the rest need a peer that speaks
// the protocol, which fakePostgres below does. That is what makes the failures
// assertable: each one is a step that did not happen, and the error has to say
// which. A migration that succeeds needs a real database, so that path is
// tests/integration/migrate_test.go's.

func TestNewPostgresDBRejectsAMalformedDSN(t *testing.T) {
	tests := []struct {
		name string
		dsn  string
		want string
	}{
		{
			// A port that is not a number. The DSN is parsed inside the dialector,
			// so this is refused before any connection is attempted and the failure
			// is a configuration error rather than a network one.
			name: "the port is not a number",
			dsn:  "postgres://user:secret@127.0.0.1:not-a-port/events",
			want: "failed to connect to database",
		},
		{
			// The keyword form of the same setting, with a mode that does not
			// exist. Quietly treating an unknown sslmode as its default would leave
			// a deployment believing it had asked for TLS when it had not.
			name: "sslmode is not a mode",
			dsn:  "host=127.0.0.1 port=5432 user=user dbname=events sslmode=sort-of",
			want: "failed to connect to database",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db, err := NewPostgresDB(context.Background(), test.dsn)
			if err == nil {
				t.Fatalf("NewPostgresDB(%q) = %v, want an error", test.dsn, db)
			}
			if db != nil {
				t.Errorf("NewPostgresDB(%q) returned a database alongside its error", test.dsn)
			}
			if !strings.Contains(err.Error(), test.want) {
				t.Errorf("NewPostgresDB(%q) error = %v, want it to mention %q", test.dsn, err, test.want)
			}
		})
	}
}

// unlistened returns an address nothing is listening on, and nothing can be.
//
// The port is held by a socket that is bound and never listens: a connection for
// an address with no listener is refused, and while this test holds the port
// nobody else can take it — not another listener, which is refused the bind, and
// not the kernel's ephemeral allocator, which skips a port that is in use.
//
// The obvious spelling is a port that is bound and then released, and it is a
// different address by the time it is dialled: it belongs to whoever takes it
// next, another test binary on the same machine among the candidates. The case
// that uses this carries no deadline of its own, so a peer that took the port and
// said nothing would hold the suite until its timeout rather than failing it.
func unlistened(t *testing.T) string {
	t.Helper()

	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socket: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })

	// No port requested: the kernel picks a free one, which the bind then keeps
	// for the life of the test.
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	bound, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatalf("getsockname: %v", err)
	}
	return fmt.Sprintf("127.0.0.1:%d", bound.(*syscall.SockaddrInet4).Port)
}

// silentPostgres accepts every connection and then says nothing at all.
//
// It is the failure the deadline in NewPostgresDB exists for: the dial succeeds,
// so nothing distinguishes a host that is slow from one that has stopped
// answering, and only the context ends the wait. The connections are held open
// rather than closed, because a closed one would be reported as a reset.
func silentPostgres(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	var mu sync.Mutex
	var held []net.Conn
	t.Cleanup(func() {
		_ = listener.Close()

		mu.Lock()
		defer mu.Unlock()
		for _, conn := range held {
			_ = conn.Close()
		}
	})

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, conn)
			mu.Unlock()
		}
	}()

	return listener.Addr().String()
}

func TestNewPostgresDBReportsADatabaseItCannotReach(t *testing.T) {
	tests := []struct {
		name string
		// endpoint is an address that cannot be reached in one of the two ways
		// there are: nothing listening, or something listening that never answers.
		endpoint func(t *testing.T) string
		canceled bool
		timeout  time.Duration
		wantIs   error
	}{
		{
			name:     "nothing is listening on the address",
			endpoint: unlistened,
		},
		{
			name:     "the context is already done",
			endpoint: unlistened,
			canceled: true,
			wantIs:   context.Canceled,
		},
		{
			// The one the deadline is for, and the reason it is worth a case of
			// its own: a refused dial fails on its own, so a canceled context
			// proves nothing about a peer that is merely not answering. The
			// deadline is short because the alternative to it is a wait with no
			// end — pgx sets no connect timeout of its own.
			name:     "the peer accepts the connection and never answers",
			endpoint: silentPostgres,
			timeout:  250 * time.Millisecond,
			wantIs:   context.DeadlineExceeded,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			var cancel context.CancelFunc
			switch {
			case test.canceled:
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case test.timeout > 0:
				ctx, cancel = context.WithTimeout(ctx, test.timeout)
			}
			if cancel != nil {
				defer cancel()
			}

			dsn := fmt.Sprintf("postgres://user:secret@%s/events?sslmode=disable", test.endpoint(t))
			db, err := NewPostgresDB(ctx, dsn)
			if err == nil {
				t.Fatalf("NewPostgresDB() = %v, want an error", db)
			}
			if db != nil {
				t.Errorf("NewPostgresDB() returned a database alongside its error")
			}
			if !strings.Contains(err.Error(), "failed to ping database") {
				t.Errorf("NewPostgresDB() error = %v, want it to name the failed ping", err)
			}
			if test.wantIs != nil && !errors.Is(err, test.wantIs) {
				t.Errorf("NewPostgresDB() error = %v, want it to wrap %v", err, test.wantIs)
			}
		})
	}
}

func TestNewPostgresDBReportsAFailedMigration(t *testing.T) {
	server := newFakePostgres(t)
	server.refusing.Store(true)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	db, err := NewPostgresDB(ctx, server.dsn())
	if err == nil {
		t.Fatalf("NewPostgresDB() = %v, want the failed migration reported", db)
	}
	if db != nil {
		t.Errorf("NewPostgresDB() returned a database alongside its error")
	}
	if !strings.Contains(err.Error(), "failed to migrate tables") {
		t.Fatalf("NewPostgresDB() error = %v, want it to name the failed migration", err)
	}

	// This is the failure a real server cannot be asked for on demand — one that
	// goes away between the ping and the migration — and the check below is what
	// separates it from a connection that was never made. Only when the ping was
	// fine does the error mean the schema is the problem.
	if strings.Contains(err.Error(), "failed to ping database") {
		t.Errorf("NewPostgresDB() error = %v, want the connection to have been established", err)
	}
}

// TestNewPostgresDBClosesThePoolWhenItFails pins the one thing a caller cannot
// do for itself.
//
// gorm.Open has already dialled by the time anything below it can fail, and the
// only handle that can close the pool is the one being returned as an error. So
// a failure that returns without closing leaves a live pool with no owner: the
// caller cannot retry without building another one, and cannot clean up the one
// it was told about. The error path is the one that repeats — a supervisor loop
// or an orchestrator restarting the pod leaks another pool each time, and
// nothing reports it.
//
// The observable difference is at the socket. A closed pool hangs up; a leaked
// one holds its idle connection open for the life of the process.
//
// The failed migration is the arm that can tell the two apart, and it is the
// only one here for that reason. A failed ping looks like it should be the
// other, and it is not: pgx discards a connection whose ping came back an
// error, so the server sees that one hang up whether this function closes the
// pool or not. Asserting it would be asserting pgx's behaviour with this
// service's name on it.
func TestNewPostgresDBClosesThePoolWhenItFails(t *testing.T) {
	server := newFakePostgres(t)
	server.refusing.Store(true)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	db, err := NewPostgresDB(ctx, server.dsn())
	if err == nil {
		t.Fatalf("NewPostgresDB() = %v, want the failed migration reported", db)
	}
	if !strings.Contains(err.Error(), "failed to migrate tables") {
		t.Fatalf("NewPostgresDB() error = %v, want it to name the failed migration", err)
	}

	if !server.awaitHangup(2 * time.Second) {
		t.Error("the pool is still open: the client never hung up, so its connections belong to a handle the caller was never given")
	}
}

// fakePostgres answers the startup handshake and the ping, and can refuse every
// statement after it.
//
// It is not a database and it executes nothing: it is the peer a failed
// migration needs, one that let the ping through and then refused the first
// statement goose sent. The handshake is the minimum pgx needs to call a
// connection open.
type fakePostgres struct {
	listener net.Listener

	// hangup is closed the first time a client stops talking on a connection,
	// which is what closing a pool looks like from this side. A pool that was
	// dropped on the floor never closes one, so nothing arrives here at all.
	hangup    chan struct{}
	hangupOne sync.Once

	// refusing answers every statement with an error, which is what a database
	// that goes away between the ping and the migration looks like from here.
	refusing atomic.Bool
}

func newFakePostgres(t *testing.T) *fakePostgres {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	server := &fakePostgres{listener: listener, hangup: make(chan struct{})}
	go server.serve()
	return server
}

func (f *fakePostgres) serve() {
	for {
		conn, err := f.listener.Accept()
		if err != nil {
			return
		}
		go f.handle(conn)
	}
}

// dsn names this server with TLS off, so the handshake below is the only one
// that can happen: nothing here should be able to fail for a reason the test
// did not arrange.
func (f *fakePostgres) dsn() string {
	return fmt.Sprintf("postgres://user:secret@%s/events?sslmode=disable", f.listener.Addr())
}

// awaitHangup reports whether a client stopped talking within the deadline.
//
// The wait is bounded rather than immediate because closing a pool is what ends
// the conversation, and that is a message in flight for a moment. The failing
// case is not slow, it is silent: a connection left idle in an unclosed pool
// stays open until the process exits, so the deadline is what the test waits out
// when the close did not happen.
func (f *fakePostgres) awaitHangup(within time.Duration) bool {
	select {
	case <-f.hangup:
		return true
	case <-time.After(within):
		return false
	}
}

func (f *fakePostgres) handle(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		f.hangupOne.Do(func() { close(f.hangup) })
	}()

	// The startup message carries no type byte: a length, the protocol version,
	// then the parameters.
	if err := discardStartup(conn); err != nil {
		return
	}
	writeAuthenticationOK(conn)
	for _, parameter := range [][2]string{
		{"server_version", "16.4"},
		{"client_encoding", "UTF8"},
		{"DateStyle", "ISO, MDY"},
		{"integer_datetimes", "on"},
		{"standard_conforming_strings", "on"},
	} {
		writeParameterStatus(conn, parameter[0], parameter[1])
	}
	writeBackendKeyData(conn)
	writeReadyForQuery(conn)

	for {
		kind, payload, err := readMessage(conn)
		if err != nil {
			return
		}

		switch kind {
		case 'X': // Terminate
			return
		case 'Q':
			// The simple protocol, which carries the ping and the DDL gorm runs
			// without parameters. A ping is a comment and not a statement, and it
			// is never refused: a database that refuses the ping is the other
			// failure, and the one this fake models happened after it.
			if strings.HasPrefix(string(payload), "--") {
				_ = writeMessage(conn, 'I', nil) // EmptyQueryResponse
				writeReadyForQuery(conn)
				continue
			}

			statement := strings.TrimSuffix(string(payload), "\x00")
			if f.refused(conn, false) {
				continue
			}
			_ = writeMessage(conn, 'C', []byte(commandTag(statement)+"\x00"))
			writeReadyForQuery(conn)
		case 'P':
			// Parse. The migration's introspection comes through here, cached by
			// pgx under a name of its own making.
			if f.refused(conn, true) {
				continue
			}
			_ = writeMessage(conn, '1', nil) // ParseComplete
		case 'D':
			// Describe. NoData is how this fake says what an empty database says:
			// the table the migration is asking about is not there, so the
			// migration creates it.
			_ = writeMessage(conn, 'n', nil)
		case 'C':
			_ = writeMessage(conn, '3', nil) // CloseComplete
		case 'S':
			writeReadyForQuery(conn)
		case 'H': // a flush asks for no reply of its own
		default:
			writeErrorResponse(conn, "this server does not speak that")
			writeReadyForQuery(conn)
		}
	}
}

// refused reports whether the server is refusing statements. A refusal is
// answered here so the arms above stay about the protocol: an error,
// then the rest of the batch discarded, then the ReadyForQuery that leaves the
// connection open — which is what makes the caller see a failed statement
// rather than a broken connection.
func (f *fakePostgres) refused(conn net.Conn, inBatch bool) bool {
	if !f.refusing.Load() {
		return false
	}

	writeErrorResponse(conn, "this database is refusing statements")
	if inBatch {
		if err := drainUntilSync(conn); err != nil {
			return true
		}
	}
	writeReadyForQuery(conn)
	return true
}

// commandTag is what a server reports it has done: the verb the statement
// starts with, which is all pgx reads out of it.
func commandTag(statement string) string {
	fields := strings.Fields(statement)
	if len(fields) == 0 {
		return ""
	}
	return strings.ToUpper(fields[0])
}

// The writes below ignore their error on purpose: a connection that has gone
// away means the client is gone too, and the read loop finds out on its next
// turn. There is no one to report a broken pipe to from inside a fake.

func writeMessage(conn io.Writer, kind byte, payload []byte) error {
	message := make([]byte, 0, 5+len(payload))
	message = append(message, kind)
	message = binary.BigEndian.AppendUint32(message, uint32(4+len(payload)))
	message = append(message, payload...)

	_, err := conn.Write(message)
	return err
}

func writeAuthenticationOK(conn io.Writer) {
	_ = writeMessage(conn, 'R', []byte{0, 0, 0, 0})
}

func writeParameterStatus(conn io.Writer, name, value string) {
	_ = writeMessage(conn, 'S', append([]byte(name+"\x00"), []byte(value+"\x00")...))
}

func writeBackendKeyData(conn io.Writer) {
	_ = writeMessage(conn, 'K', []byte{0, 0, 0, 1, 0, 0, 0, 1})
}

func writeReadyForQuery(conn io.Writer) {
	_ = writeMessage(conn, 'Z', []byte{'I'})
}

func writeErrorResponse(conn io.Writer, message string) {
	_ = writeMessage(conn, 'E', []byte("SERROR\x00VERROR\x00C42P01\x00M"+message+"\x00\x00"))
}

// discardStartup reads the message a client opens a connection with.
func discardStartup(conn io.Reader) error {
	header := make([]byte, 4)
	if _, err := io.ReadFull(conn, header); err != nil {
		return err
	}

	size := int(binary.BigEndian.Uint32(header))
	if size < 8 {
		return fmt.Errorf("startup message of %d bytes is too short", size)
	}
	// The parameters that follow are not read: nothing below depends on which
	// user or database was named.
	_, err := io.CopyN(io.Discard, conn, int64(size-4))
	return err
}

// readMessage reads one typed message: a kind byte, a length, and that many
// bytes of payload.
func readMessage(conn io.Reader) (byte, []byte, error) {
	header := make([]byte, 5)
	if _, err := io.ReadFull(conn, header); err != nil {
		return 0, nil, err
	}

	size := int(binary.BigEndian.Uint32(header[1:]))
	if size < 4 {
		return 0, nil, fmt.Errorf("message of %d bytes is too short", size)
	}

	payload := make([]byte, size-4)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return 0, nil, err
	}
	return header[0], payload, nil
}

// drainUntilSync consumes the rest of a batch, which a server does once it has
// reported an error: the statements after the failure are discarded, and the
// client's Sync is what ends it.
func drainUntilSync(conn io.Reader) error {
	for {
		kind, _, err := readMessage(conn)
		if err != nil {
			return err
		}
		if kind == 'S' {
			return nil
		}
	}
}
