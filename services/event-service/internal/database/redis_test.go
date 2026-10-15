package database

import (
	"bufio"
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testnet"
)

// These tests are about the two refusals NewRedisClient can make before it
// returns a client, and about the one thing it returns when neither happens.
// The happy path needs a Redis; the refusals do not, which is the point — the
// service is expected to fail to start against a Redis that is not there, and
// that failure has to be the caller's to see rather than a client that looks
// usable and answers every command with an error.

func TestNewRedisClientRejectsAMalformedURL(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want string
	}{
		{
			// The address on its own, which is what a setting copied out of a
			// compose file looks like. url.Parse reads "localhost" as the scheme,
			// so the refusal is the scheme check rather than a dial.
			name: "no scheme at all",
			url:  "localhost:6379",
			want: "invalid URL scheme",
		},
		{
			// A URL for the wrong thing entirely. ParseURL accepts exactly two
			// schemes, and anything else has to be refused here rather than turned
			// into a client aimed at a host that will never speak RESP.
			name: "a scheme Redis does not have",
			url:  "http://redis:6379",
			want: "invalid URL scheme",
		},
		{
			name: "the port is not a number",
			url:  "redis://redis:not-a-port",
			want: "failed to parse redis URL",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, err := NewRedisClient(context.Background(), test.url)
			if err == nil {
				t.Fatalf("NewRedisClient(%q) = %v, want an error", test.url, client)
			}
			if client != nil {
				t.Errorf("NewRedisClient(%q) returned a client alongside its error", test.url)
			}
			if !strings.Contains(err.Error(), test.want) {
				t.Errorf("NewRedisClient(%q) error = %v, want it to mention %q", test.url, err, test.want)
			}
		})
	}
}

func TestNewRedisClientReportsARedisThatDoesNotAnswer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := NewRedisClient(ctx, "redis://"+testnet.DeadAddr(t)+"/0")
	if err == nil {
		t.Fatalf("NewRedisClient() = %v, want an error", client)
	}
	if client != nil {
		t.Errorf("NewRedisClient() returned a client alongside its error: %v", client)
	}
	// The ping is what the caller is told about: an unreachable Redis and a Redis
	// that accepts the connection and closes it fail the same way here, and both
	// have to fail before the caller is handed something it would go on to use.
	if !strings.Contains(err.Error(), "failed to ping redis") {
		t.Errorf("NewRedisClient() error = %v, want it to name the failed ping", err)
	}
}

func TestNewRedisClientAcceptsARedisThatAnswers(t *testing.T) {
	// The one path that returns a client, and the only way to reach it without a
	// Redis is to answer the handshake. HELLO is refused, which is how go-redis
	// falls back to RESP2 against a server that predates it — a real Redis
	// answers it, but nothing here needs RESP3 to prove the ping came back.
	addr := serveRedisLine(t, func(command string) string {
		switch command {
		case "HELLO":
			return "-ERR unknown command 'HELLO'"
		case "PING":
			return "+PONG"
		default:
			return "+OK"
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := NewRedisClient(ctx, "redis://"+addr+"/0")
	if err != nil {
		t.Fatalf("NewRedisClient() error = %v, want nil", err)
	}
	if client == nil {
		t.Fatal("NewRedisClient() = nil, want a client")
	}
	t.Cleanup(func() { _ = client.Close() })

	// The handshake is only worth anything if the connection it produced is
	// usable, so the client is asked to do the one thing the constructor did.
	if err := client.Ping(ctx).Err(); err != nil {
		t.Errorf("Ping() error = %v, want nil", err)
	}
}

// serveRedisLine starts a server that reads commands off the wire and answers
// each with what reply returns.
//
// go-redis sends a command as a RESP array with one argument per line, so the
// command's name is the first line that IS a name rather than a length — enough
// to stand in for a Redis the constructor only has to ping, without
// implementing one. Nothing is answered but the handshake and the ping, because
// nothing else needs to be: a reply the caller never reads is a reply the test
// would not be asserting on.
func serveRedisLine(t *testing.T, reply func(command string) string) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()

				reader := bufio.NewReader(conn)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}

					if command := strings.ToUpper(strings.TrimSpace(line)); commandsAnswered[command] {
						if _, err := io.WriteString(conn, reply(command)+"\r\n"); err != nil {
							return
						}
					}
				}
			}()
		}
	}()

	return listener.Addr().String()
}

// commandsAnswered is what go-redis sends on a connection it is opening: HELLO
// for the protocol, CLIENT SETINFO for its own identity, SELECT when the URL
// names a database, and the ping the constructor makes.
var commandsAnswered = map[string]bool{
	"HELLO":  true,
	"CLIENT": true,
	"SELECT": true,
	"PING":   true,
}
