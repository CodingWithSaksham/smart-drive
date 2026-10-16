package queue

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/google/uuid"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/contract"
)

// The contract's own fixtures, the same bytes the contract package's suite
// reads. An invalid one is what a producer speaking a contract this deployment
// does not implement sends, and it is the case the taxonomy treats apart from
// every other failure.
const fixtureDir = "../../tests/testdata/contract"

// idlePoll is how long the fake pretends to long-poll an empty queue. Without
// it the double returns instantly and the loop under test spins as fast as the
// scheduler allows, which makes a poll count meaningless.
const idlePoll = 2 * time.Millisecond

// deleteWait is how long a test waits for the behaviour it is asserting before
// calling it absent. Three seconds is far longer than any of these paths take.
const deleteWait = 3 * time.Second

// ── the double ────────────────────────────────────────────────────────────────

// fakeSQS is a hand-written stand-in for the four SQS calls this package makes.
// It records what it was asked to do — the deletes above all, because which
// messages were acknowledged is the entire behaviour under test.
type fakeSQS struct {
	mu sync.Mutex

	messages     []types.Message // handed out one per poll, in order
	polls        int             // ReceiveMessage calls
	deletes      []string        // receipt handle of every acknowledged message
	deleteTries  int             // DeleteMessage calls, acknowledged or refused
	sends        []string        // body of every SendMessage
	attributes   map[string]string
	receiveErr   error
	sendErr      error
	deleteErr    error
	attributeErr error
}

func (f *fakeSQS) SendMessage(_ context.Context, params *sqs.SendMessageInput, _ ...func(*sqs.Options)) (*sqs.SendMessageOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.sendErr != nil {
		return nil, f.sendErr
	}
	f.sends = append(f.sends, aws.ToString(params.MessageBody))
	return &sqs.SendMessageOutput{MessageId: aws.String("sent-" + strconv.Itoa(len(f.sends)))}, nil
}

func (f *fakeSQS) ReceiveMessage(ctx context.Context, _ *sqs.ReceiveMessageInput, _ ...func(*sqs.Options)) (*sqs.ReceiveMessageOutput, error) {
	f.mu.Lock()
	f.polls++

	if f.receiveErr != nil {
		err := f.receiveErr
		f.mu.Unlock()
		return nil, err
	}
	if len(f.messages) == 0 {
		f.mu.Unlock()
		// An idle queue, standing in for the long poll.
		select {
		case <-ctx.Done():
		case <-time.After(idlePoll):
		}
		return &sqs.ReceiveMessageOutput{}, nil
	}

	message := f.messages[0]
	f.messages = f.messages[1:]
	f.mu.Unlock()

	return &sqs.ReceiveMessageOutput{Messages: []types.Message{message}}, nil
}

func (f *fakeSQS) DeleteMessage(_ context.Context, params *sqs.DeleteMessageInput, _ ...func(*sqs.Options)) (*sqs.DeleteMessageOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.deleteTries++
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	f.deletes = append(f.deletes, aws.ToString(params.ReceiptHandle))
	return &sqs.DeleteMessageOutput{}, nil
}

func (f *fakeSQS) GetQueueAttributes(_ context.Context, _ *sqs.GetQueueAttributesInput, _ ...func(*sqs.Options)) (*sqs.GetQueueAttributesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.attributeErr != nil {
		return nil, f.attributeErr
	}
	return &sqs.GetQueueAttributesOutput{Attributes: f.attributes}, nil
}

func (f *fakeSQS) deleted() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deletes...)
}

func (f *fakeSQS) pollCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.polls
}

func (f *fakeSQS) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sends...)
}

// deleteAttempts counts the deletes the loop asked for, which is what a queue
// that refused one leaves visible: an acknowledgement the queue never took
// records nothing, and the attempt is the whole of the exchange.
func (f *fakeSQS) deleteAttempts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.deleteTries
}

// stallingSQS holds its receive until the loop's context is cancelled. A real
// long poll is exactly this — a receive that is still in flight when the caller
// stops — so it is the only shape that reaches the branch where the loop learns
// about the cancellation from the failed receive rather than from its own check
// at the top.
type stallingSQS struct {
	*fakeSQS

	entered     chan struct{}
	enteredOnce sync.Once
}

func (f *stallingSQS) ReceiveMessage(ctx context.Context, _ *sqs.ReceiveMessageInput, _ ...func(*sqs.Options)) (*sqs.ReceiveMessageOutput, error) {
	f.enteredOnce.Do(func() { close(f.entered) })

	<-ctx.Done()
	// Wrapped, as the SDK wraps it: the loop has to return the poll's own
	// cancellation rather than the transport's rendering of it.
	return nil, fmt.Errorf("receive: %w", ctx.Err())
}

// cancelOnDeliverSQS cancels the loop's context in the same breath as handing a
// message over, which is the shutdown race a real service hits: a long poll
// returns just as the caller stops, and the message it brought must not be
// handled after that. Cancelling from the test's goroutine instead would race
// its way into either branch and prove neither.
type cancelOnDeliverSQS struct {
	*fakeSQS

	cancel context.CancelFunc
}

func (f *cancelOnDeliverSQS) ReceiveMessage(ctx context.Context, params *sqs.ReceiveMessageInput, opts ...func(*sqs.Options)) (*sqs.ReceiveMessageOutput, error) {
	out, err := f.fakeSQS.ReceiveMessage(ctx, params, opts...)
	f.cancel()
	return out, err
}

// syncWriter is the standard logger's output during a test that reads it back.
// The lines are written from the consumer's goroutine and read from the test's,
// so the accessor takes the same lock the writer does.
type syncWriter struct {
	mu      sync.Mutex
	written strings.Builder
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.written.Write(p)
}

func (w *syncWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.written.String()
}

// captureLog redirects the standard logger for the rest of the test and gives
// back what was written. One delivery's outcome is only observable in a line —
// a panic that was recovered, say — and nothing else in the process can be
// asked what it logged.
func captureLog(t *testing.T) *syncWriter {
	t.Helper()

	capture := &syncWriter{}
	previous := log.Writer()
	log.SetOutput(capture)
	t.Cleanup(func() { log.SetOutput(previous) })

	return capture
}

// ── fixtures and helpers ──────────────────────────────────────────────────────

func fixture(t *testing.T, name string) string {
	t.Helper()

	body, err := os.ReadFile(filepath.Join(fixtureDir, name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(body)
}

// settings is a valid configuration, so a test only has to change the field it
// is about.
func settings() Settings {
	return Settings{
		JobQueueURL:       "http://queue/job",
		ResultsQueueURL:   "http://queue/results",
		Region:            "us-east-1",
		WaitTimeSeconds:   20,
		VisibilityTimeout: 60 * time.Second,
	}
}

func clientFor(t *testing.T, api sqsAPI) *Client {
	t.Helper()

	client, err := newWithAPI(settings(), api)
	if err != nil {
		t.Fatalf("newWithAPI: %v", err)
	}
	return client
}

// message builds the shape SQS hands over: an id, a receipt handle, a body, and
// the receive count the last delivery is decided from.
func message(id, handle, body string, receiveCount int) types.Message {
	return types.Message{
		MessageId:     aws.String(id),
		ReceiptHandle: aws.String(handle),
		Body:          aws.String(body),
		Attributes: map[string]string{
			string(types.MessageSystemAttributeNameApproximateReceiveCount): strconv.Itoa(receiveCount),
		},
	}
}

// redrivePolicy renders the attribute the way AWS does: the policy as a JSON
// string, with the maximum as a string inside it.
func redrivePolicy(maxReceiveCount string) map[string]string {
	return map[string]string{
		string(types.QueueAttributeNameRedrivePolicy): `{"deadLetterTargetArn":` +
			`"arn:aws:sqs:us-east-1:000000000000:results-dlq","maxReceiveCount":"` +
			maxReceiveCount + `"}`,
	}
}

// failedResult is a terminal failure as the peer publishes one: status failed,
// an empty ranking, and the failure's code in error.
func failedResult(jobKey string) string {
	return `{"message_type":"result","schema_version":"1.0",` +
		`"job_key":"` + jobKey + `",` +
		`"event_id":"5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f",` +
		`"photo_id":"b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d",` +
		`"status":"failed","faces_detected":0,"matches":[],` +
		`"error":"unreadable_image","processed_at":1730000004}`
}

const validJobKey = "evt:5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f/photo:b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d"

// consumer is a running ConsumeResults, and the handle a test stops it with.
type consumer struct {
	cancel  context.CancelFunc
	done    chan error
	result  error
	stopped bool
}

func start(t *testing.T, client *Client, handle ResultHandler) *consumer {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.ConsumeResults(ctx, handle) }()

	running := &consumer{cancel: cancel, done: done}
	t.Cleanup(func() {
		if !running.stopped {
			running.stop(t)
		}
	})
	return running
}

// stop cancels the loop and waits for it to return, which is also what makes
// the delete assertions that follow sound: once ConsumeResults has returned,
// nothing can acknowledge another message.
func (c *consumer) stop(t *testing.T) error {
	t.Helper()

	if c.stopped {
		return c.result
	}
	c.stopped = true
	c.cancel()

	select {
	case c.result = <-c.done:
	case <-time.After(5 * time.Second):
		t.Fatal("ConsumeResults did not return after its context was cancelled")
	}
	return c.result
}

// waitFor polls until the condition holds, so a test asserts a behaviour rather
// than sleeping for longer than it thinks the behaviour takes.
func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()

	deadline := time.Now().Add(deleteWait)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// draining returns a condition that holds once the loop has finished the
// message it was given and come back for another — which is what makes "and
// nothing was deleted" a statement about a finished decision rather than a race.
func draining(fake *fakeSQS) func() bool {
	return func() bool { return fake.pollCount() >= 2 }
}

func handleReturning(err error, calls *atomic.Int32) ResultHandler {
	// The message is ignored: this helper is about the outcome a handler
	// reports, and the queue's decision is the same whichever arm of the
	// envelope the body filled.
	return func(context.Context, contract.Message, Delivery) error {
		calls.Add(1)
		return err
	}
}

// ── publishing ────────────────────────────────────────────────────────────────

func TestPublishJob(t *testing.T) {
	job := contract.Job{
		MessageType:   contract.MessageTypeJob,
		SchemaVersion: contract.SchemaVersion,
		JobKey:        validJobKey,
		EventID:       uuid.MustParse("5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f"),
		PhotoID:       uuid.MustParse("b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d"),
		Bucket:        "smartdrive-event-photos",
		ObjectKey:     "events/5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f/b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d.jpg",
		EnqueuedAt:    1730000000,
	}

	t.Run("a job is sent as the contract encodes it", func(t *testing.T) {
		fake := &fakeSQS{}
		if err := clientFor(t, fake).PublishJob(context.Background(), job); err != nil {
			t.Fatalf("PublishJob: %v", err)
		}

		sent := fake.sent()
		if len(sent) != 1 {
			t.Fatalf("sent %d messages, want 1", len(sent))
		}
		// The body has to be a job this service would itself accept: the
		// contract reads its own output back before anything leaves.
		decoded, err := contract.DecodeJob([]byte(sent[0]))
		if err != nil {
			t.Fatalf("the published body does not decode: %v", err)
		}
		if decoded.JobKey != job.JobKey || decoded.ObjectKey != job.ObjectKey {
			t.Fatalf("published job = %+v, want job_key %s and object_key %s",
				decoded, job.JobKey, job.ObjectKey)
		}
	})

	t.Run("a job the contract refuses is never sent", func(t *testing.T) {
		fake := &fakeSQS{}
		signed := job
		signed.Bucket = "https://bucket.example.com/?X-Amz-Signature=secret"

		if err := clientFor(t, fake).PublishJob(context.Background(), signed); err == nil {
			t.Fatal("PublishJob accepted a bucket carrying a signed URL")
		}
		if sent := fake.sent(); len(sent) != 0 {
			t.Fatalf("sent %d messages for a job the contract refuses, want 0", len(sent))
		}
	})

	t.Run("a send failure is reported with its operation and queue", func(t *testing.T) {
		fake := &fakeSQS{sendErr: errors.New("connection reset")}
		err := clientFor(t, fake).PublishJob(context.Background(), job)

		if !errors.Is(err, fake.sendErr) {
			t.Fatalf("PublishJob error = %v, want it to wrap the send failure", err)
		}
		for _, want := range []string{job.JobKey, settings().JobQueueURL} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("PublishJob error %q does not name %q", err, want)
			}
		}
	})
}

// ── settings ──────────────────────────────────────────────────────────────────

func TestNewRejectsUnusableSettings(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Settings)
		want   string
	}{
		{"no region", func(s *Settings) { s.Region = "" }, "region"},
		{"no job queue", func(s *Settings) { s.JobQueueURL = "" }, "job queue"},
		{"no results queue", func(s *Settings) { s.ResultsQueueURL = "" }, "results queue"},
		{"negative wait", func(s *Settings) { s.WaitTimeSeconds = -1 }, "wait time"},
		// Zero turns long polling off, so an idle queue answers instantly and
		// the consumer polls as fast as the network allows.
		{"no wait, which disables long polling", func(s *Settings) { s.WaitTimeSeconds = 0 }, "wait time"},
		{"wait past the long-poll maximum", func(s *Settings) { s.WaitTimeSeconds = 21 }, "wait time"},
		{"no visibility timeout", func(s *Settings) { s.VisibilityTimeout = 0 }, "visibility timeout"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			bad := settings()
			testCase.mutate(&bad)

			_, err := New(context.Background(), bad)
			if err == nil {
				t.Fatalf("New accepted settings with %s", testCase.name)
			}
			if !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("New error %q does not name %q", err, testCase.want)
			}
		})
	}
}

// TestAClientCarriesItsSettingsAndTreatsAnUnreadPolicyAsUnknown covers the two
// things New settles before it returns: the settings it copies onto the client,
// and what an unreadable redrive policy leaves behind.
//
// The transport is a double rather than an endpoint that answers nothing.
// Pointing New at a closed port is the obvious way to make the policy read fail
// and it costs about 0.8s: the SDK treats a refused connection as retryable and
// backs off between attempts — measured, over three runs, at 0.72s, 0.73s and
// 0.92s for a call that has nothing to wait for. On a host whose firewall drops
// packets rather than refusing them, every attempt instead waits out the connect
// timeout. Nothing below is about the SDK's retry behaviour, and newWithAPI is
// what New delegates to for every field asserted here.
func TestAClientCarriesItsSettingsAndTreatsAnUnreadPolicyAsUnknown(t *testing.T) {
	// A policy read that fails is not a failure to start: the queue may not be up
	// yet, the policy is advisory, and the consumer tries it again.
	want := settings()
	refusing := &fakeSQS{attributeErr: errors.New("connection refused")}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client, err := newWithAPI(want, refusing)
	if err != nil {
		t.Fatalf("newWithAPI: %v", err)
	}
	// What New does after building the client, against a transport that refuses
	// the one call it makes.
	client.resolveRedrive(ctx)

	if client.jobQueueURL != want.JobQueueURL || client.resultsQueueURL != want.ResultsQueueURL {
		t.Fatalf("client is pointed at %q and %q, want %q and %q",
			client.jobQueueURL, client.resultsQueueURL, want.JobQueueURL, want.ResultsQueueURL)
	}
	if client.waitTimeSeconds != 20 || client.visibility != 60 {
		t.Fatalf("client carries wait=%d visibility=%d, want 20/60", client.waitTimeSeconds, client.visibility)
	}
	// The policy was never read, so no delivery is known to be the last one and
	// nothing is given up on until the consumer gets an answer.
	if client.isLastDelivery(Delivery{ReceiveCount: 1_000_000}) {
		t.Fatal("a client whose policy read failed treats a delivery as the last one")
	}
}

func TestNewWithAPIRejectsUnusableSettings(t *testing.T) {
	// The transport-first constructor is two doors from the same room: it applies
	// the rules New applies, so a caller that reached it with a typo gets a named
	// startup failure rather than a client pointed at nothing.
	bad := settings()
	bad.VisibilityTimeout = 0

	client, err := newWithAPI(bad, &fakeSQS{})
	if err == nil {
		t.Fatal("newWithAPI accepted settings with no visibility timeout")
	}
	if client != nil {
		t.Fatalf("newWithAPI returned %+v alongside its error", client)
	}
	if !strings.Contains(err.Error(), "visibility timeout") {
		t.Fatalf("newWithAPI error %q does not name the visibility timeout", err)
	}
}

// ── consuming: the acknowledgement rule ───────────────────────────────────────

func TestConsumeResults(t *testing.T) {
	valid := fixture(t, "result_valid.json")

	t.Run("a valid result is applied and deleted once", func(t *testing.T) {
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", valid, 1)},
			attributes: redrivePolicy("5"),
		}
		var calls atomic.Int32
		running := start(t, clientFor(t, fake), handleReturning(nil, &calls))

		waitFor(t, "the message to be acknowledged", func() bool { return len(fake.deleted()) == 1 })
		running.stop(t)

		if got := fake.deleted(); len(got) != 1 || got[0] != "rh1" {
			t.Fatalf("deleted %v, want exactly [rh1]", got)
		}
		if calls.Load() != 1 {
			t.Fatalf("handler called %d times, want 1", calls.Load())
		}
	})

	t.Run("a failed result that parses is applied and deleted", func(t *testing.T) {
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", failedResult(validJobKey), 2)},
			attributes: redrivePolicy("5"),
		}
		var calls atomic.Int32
		var status atomic.Value
		running := start(t, clientFor(t, fake), func(_ context.Context, message contract.Message, _ Delivery) error {
			calls.Add(1)
			status.Store(message.Result.Status)
			return nil
		})

		waitFor(t, "the message to be acknowledged", func() bool { return len(fake.deleted()) == 1 })
		running.stop(t)

		if status.Load() != "failed" {
			t.Fatalf("handler saw status %v, want failed", status.Load())
		}
		if got := fake.deleted(); len(got) != 1 || got[0] != "rh1" {
			t.Fatalf("deleted %v, want exactly [rh1]", got)
		}
	})

	t.Run("a body that does not parse is neither handled nor deleted", func(t *testing.T) {
		// `status: processing` is a job state the peer keeps in its own
		// database and never a message state, so the contract refuses it. The
		// body carries none of job_key, event_id or photo_id in a form this
		// service may trust, so there is nothing to correlate and nobody to tell.
		body := fixture(t, "result_processing_status.json")
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", body, 1)},
			attributes: redrivePolicy("5"),
		}
		logged := captureLog(t)
		var calls atomic.Int32
		running := start(t, clientFor(t, fake), handleReturning(nil, &calls))

		waitFor(t, "the refused message to be left behind", draining(fake))
		running.stop(t)

		if calls.Load() != 0 {
			t.Fatalf("handler called %d times for a body that does not parse, want 0", calls.Load())
		}
		if got := fake.deleted(); len(got) != 0 {
			t.Fatalf("deleted %v for a body that does not parse, want nothing", got)
		}
		// Nothing of the body: it is a result the peer wrote, carrying user ids,
		// and the refusal is reported by the bounded code the contract named
		// instead. A log is not where a body belongs, however little of it there is.
		if lines := logged.String(); strings.Contains(lines, body) {
			t.Fatalf("the message body reached the log; log was:\n%s", lines)
		}
	})

	t.Run("a permanent failure is acknowledged", func(t *testing.T) {
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", valid, 1)},
			attributes: redrivePolicy("5"),
		}
		var calls atomic.Int32
		permanent := &contract.Error{Code: "unreadable_image", Permanent: true}
		running := start(t, clientFor(t, fake), handleReturning(permanent, &calls))

		waitFor(t, "the message to be acknowledged", func() bool { return len(fake.deleted()) == 1 })
		running.stop(t)

		if got := fake.deleted(); len(got) != 1 || got[0] != "rh1" {
			t.Fatalf("deleted %v, want exactly [rh1]", got)
		}
	})

	t.Run("a transient failure is left for redelivery", func(t *testing.T) {
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", valid, 1)},
			attributes: redrivePolicy("5"),
		}
		logged := captureLog(t)
		var calls atomic.Int32
		running := start(t, clientFor(t, fake), handleReturning(errors.New("database is down"), &calls))

		waitFor(t, "the transient failure to be left behind", draining(fake))
		running.stop(t)

		if calls.Load() != 1 {
			t.Fatalf("handler called %d times, want 1", calls.Load())
		}
		if got := fake.deleted(); len(got) != 0 {
			t.Fatalf("deleted %v after a transient failure, want nothing", got)
		}
		// The failure is named by its type and never by its text: it was raised
		// underneath this service, so its text can carry a signed URL or a user id
		// of any shape, and the line an operator reads is not the place for one.
		if lines := logged.String(); strings.Contains(lines, "database is down") {
			t.Fatalf("the failure's own text reached the log; log was:\n%s", lines)
		}
	})

	t.Run("a permanent failure on the last delivery is left for the dead-letter queue", func(t *testing.T) {
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", valid, 5)},
			attributes: redrivePolicy("5"),
		}
		logged := captureLog(t)
		var calls atomic.Int32
		permanent := &contract.Error{Code: "unreadable_image", Permanent: true}
		running := start(t, clientFor(t, fake), handleReturning(permanent, &calls))

		waitFor(t, "the last delivery to be left behind", draining(fake))
		running.stop(t)

		if calls.Load() != 1 {
			t.Fatalf("handler called %d times, want 1", calls.Load())
		}
		if got := fake.deleted(); len(got) != 0 {
			t.Fatalf("deleted %v on the last delivery, want nothing: redrive will not repeat it", got)
		}
		// The event, which is the only thing that reports this outcome: the
		// failure's own code, the job and photo it belonged to, the count that
		// made this delivery the last one, and the message id. Without it the
		// message is given up on in silence, which is indistinguishable from a
		// delivery this service simply never finished with.
		if lines := logged.String(); !strings.Contains(lines, "going to the dead-letter queue (code=unreadable_image, job_key="+validJobKey+", photo_id=b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d, receive_count=5, message_id=m1)") {
			t.Fatalf("no dead-letter event was logged for the permanent failure at the redrive limit; log was:\n%s", lines)
		}
	})

	t.Run("a transient failure on the last delivery is left for the dead-letter queue", func(t *testing.T) {
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", valid, 5)},
			attributes: redrivePolicy("5"),
		}
		logged := captureLog(t)
		var calls atomic.Int32
		running := start(t, clientFor(t, fake), handleReturning(errors.New("database is down"), &calls))

		waitFor(t, "the last delivery to be left behind", draining(fake))
		running.stop(t)

		if got := fake.deleted(); len(got) != 0 {
			t.Fatalf("deleted %v on the last delivery, want nothing: redrive will not repeat it", got)
		}
		// The event, and the same rule the redelivery line follows: the failure is
		// named by its type, never by the text underneath it, which was raised
		// outside this service and can carry caller data of any shape. A message
		// given up on after repeated transient failures is the ordinary way one
		// reaches the dead-letter queue, so this is the line an alarm fires on.
		if lines := logged.String(); !strings.Contains(lines, "going to the dead-letter queue (code=*errors.errorString, job_key="+validJobKey+", photo_id=b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d, receive_count=5, message_id=m1)") {
			t.Fatalf("no dead-letter event was logged for the transient failure at the redrive limit; log was:\n%s", lines)
		}
	})

	t.Run("one delivery short of the maximum is still acknowledged", func(t *testing.T) {
		// A permanent failure, for the reason this test's sibling gives at length:
		// a success is acknowledged whatever the count, so a success here would
		// pass even if the fourth delivery were read as the last one — which is
		// the one thing the subtest exists to catch.
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", valid, 4)},
			attributes: redrivePolicy("5"),
		}
		var calls atomic.Int32
		permanent := &contract.Error{Code: "unreadable_image", Permanent: true}
		running := start(t, clientFor(t, fake), handleReturning(permanent, &calls))

		waitFor(t, "the message to be acknowledged", func() bool { return len(fake.deleted()) == 1 })
		running.stop(t)

		if got := fake.deleted(); len(got) != 1 || got[0] != "rh1" {
			t.Fatalf("deleted %v, want exactly [rh1]: the fourth of five deliveries is not the last one", got)
		}
	})

	t.Run("a queue with no redrive policy is unbounded", func(t *testing.T) {
		// No policy means no last delivery, whatever the count says: redrive is
		// not waiting to collect this message, so the normal rule applies — and a
		// permanent failure is what makes that observable, a success being
		// acknowledged whatever the count.
		fake := &fakeSQS{
			messages: []types.Message{message("m1", "rh1", valid, 1_000_000)},
		}
		var calls atomic.Int32
		permanent := &contract.Error{Code: "unreadable_image", Permanent: true}
		running := start(t, clientFor(t, fake), handleReturning(permanent, &calls))

		waitFor(t, "the message to be acknowledged", func() bool { return len(fake.deleted()) == 1 })
		running.stop(t)

		if got := fake.deleted(); len(got) != 1 || got[0] != "rh1" {
			t.Fatalf("deleted %v, want exactly [rh1]: a queue with no policy has no last delivery, whatever the count says", got)
		}
	})

	t.Run("a cancelled context stops the loop without acknowledging", func(t *testing.T) {
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", valid, 1)},
			attributes: redrivePolicy("5"),
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		running := start(t, clientFor(t, fake), func(context.Context, contract.Message, Delivery) error {
			close(entered)
			<-release
			return nil
		})

		<-entered
		running.cancel() // cancelled while a message is still being handled
		close(release)

		err := running.stop(t)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ConsumeResults returned %v, want context.Canceled", err)
		}
		if got := fake.deleted(); len(got) != 0 {
			t.Fatalf("deleted %v after cancellation, want nothing", got)
		}
	})

	t.Run("a receive failure backs off instead of spinning", func(t *testing.T) {
		fake := &fakeSQS{receiveErr: errors.New("queue is unreachable")}
		running := start(t, clientFor(t, fake), handleReturning(nil, new(atomic.Int32)))

		time.Sleep(250 * time.Millisecond)
		err := running.stop(t)

		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ConsumeResults returned %v, want context.Canceled", err)
		}
		// The first poll fails at once and the loop then waits a second, so a
		// quarter-second run sees one attempt. Anything close to that number
		// means the backoff is not happening.
		if polls := fake.pollCount(); polls > 3 {
			t.Fatalf("received %d times in 250ms after a receive failure, want the loop to back off", polls)
		}
		if got := fake.deleted(); len(got) != 0 {
			t.Fatalf("deleted %v while the queue was unreachable, want nothing", got)
		}
	})

	t.Run("a receive failure that outlives its backoff is retried", func(t *testing.T) {
		// The backoff is a wait, and the wait that completes is what makes the
		// next attempt happen. The test above cancels during that wait and takes
		// the branch that returns, so only a failure older than the backoff
		// reaches the retry.
		fake := &fakeSQS{receiveErr: errors.New("queue is unreachable")}
		running := start(t, clientFor(t, fake), handleReturning(nil, new(atomic.Int32)))

		waitFor(t, "the retry after the backoff", func() bool { return fake.pollCount() >= 2 })
		err := running.stop(t)

		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ConsumeResults returned %v, want context.Canceled", err)
		}
		if got := fake.deleted(); len(got) != 0 {
			t.Fatalf("deleted %v after a retried receive, want nothing", got)
		}
	})

	t.Run("a context cancelled while a receive is in flight stops the loop", func(t *testing.T) {
		// The ordinary shutdown happens inside a long poll: the receive fails
		// with the cancellation, and the loop has to return it rather than log an
		// unreachable queue and back off for another attempt at a service that is
		// stopping.
		fake := &stallingSQS{fakeSQS: &fakeSQS{}, entered: make(chan struct{})}
		running := start(t, clientFor(t, fake), handleReturning(nil, new(atomic.Int32)))

		<-fake.entered
		err := running.stop(t)

		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ConsumeResults returned %v, want context.Canceled from the cancelled receive", err)
		}
		if got := fake.deleted(); len(got) != 0 {
			t.Fatalf("deleted %v while the loop was stopping, want nothing", got)
		}
	})

	t.Run("a message that arrives as the poll is stopping is not handled", func(t *testing.T) {
		// Shutdown racing a delivery: the poll came back with a message and the
		// caller stopped in the same instant. Handling it would be work done after
		// the service said it was stopping, so the loop returns before starting.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		fake := &cancelOnDeliverSQS{
			fakeSQS: &fakeSQS{
				messages:   []types.Message{message("m1", "rh1", valid, 1)},
				attributes: redrivePolicy("5"),
			},
			cancel: cancel,
		}
		var calls atomic.Int32

		err := clientFor(t, fake).ConsumeResults(ctx, handleReturning(nil, &calls))

		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ConsumeResults returned %v, want context.Canceled", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("handler called %d times for a message that arrived as the loop stopped, want 0", calls.Load())
		}
		if got := fake.deleted(); len(got) != 0 {
			t.Fatalf("deleted %v for a message that was never handled, want nothing", got)
		}
	})

	t.Run("a nil handler is refused before the queue is polled", func(t *testing.T) {
		fake := &fakeSQS{}

		err := clientFor(t, fake).ConsumeResults(context.Background(), nil)
		if err == nil {
			t.Fatal("ConsumeResults accepted a nil handler")
		}
		if !strings.Contains(err.Error(), "handler") {
			t.Fatalf("ConsumeResults error %q does not name the handler", err)
		}
		if polls := fake.pollCount(); polls != 0 {
			t.Fatalf("polled %d times for a call that cannot consume anything, want 0", polls)
		}
	})

	t.Run("a delete the queue refuses leaves the message for redelivery", func(t *testing.T) {
		// The handler's work is durable either way, so a refused acknowledgement
		// costs one redelivery and nothing else — but it does cost it. What can be
		// held against the client here is the attempt and its report: the fake
		// records a receipt handle only for a delete it accepted, so a count of
		// attempts is the whole of what this delivery was told, and the queue
		// keeping the message is exactly what has to be visible as a redelivery
		// rather than passed over as a finished message.
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", valid, 1)},
			attributes: redrivePolicy("5"),
			deleteErr:  errors.New("the receipt handle is no longer valid"),
		}
		logged := captureLog(t)
		running := start(t, clientFor(t, fake), handleReturning(nil, new(atomic.Int32)))

		waitFor(t, "the delete the queue refused", func() bool { return fake.deleteAttempts() >= 1 })
		waitFor(t, "the loop to move on to the next receive", draining(fake))
		running.stop(t)

		// Exactly one attempt for one message: a loop that never asked would be
		// moving on from a message it never acknowledged, and a loop that asked
		// again would be retrying an acknowledgement the queue has already
		// refused.
		if tries := fake.deleteAttempts(); tries != 1 {
			t.Fatalf("asked the queue to acknowledge the message %d times, want exactly 1", tries)
		}
		if got := fake.deleted(); len(got) != 0 {
			t.Fatalf("recorded %v as acknowledged, want nothing: the queue refused the delete", got)
		}
		// The refusal has to reach an operator as a redelivery. A client that let
		// it pass without a word would have the message coming back with nothing
		// to say why, which is the shape of an acknowledgement it never got.
		if lines := logged.String(); !strings.Contains(lines, "acknowledging a result failed, so it will be redelivered (message_id=m1)") {
			t.Fatalf("the refused acknowledgement was not reported as a redelivery; log was:\n%s", lines)
		}
	})

	t.Run("a body that does not parse on the last delivery is a dead-letter event", func(t *testing.T) {
		// A refused body carries no job_key to correlate and no caller to tell, so
		// the line logged as the message goes to the dead-letter queue is the only
		// thing that says it was given up on. Nothing is acknowledged: that is
		// what hands the payload to the dead-letter queue rather than dropping it.
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", fixture(t, "result_processing_status.json"), 5)},
			attributes: redrivePolicy("5"),
		}
		logged := captureLog(t)
		var calls atomic.Int32
		running := start(t, clientFor(t, fake), handleReturning(nil, &calls))

		waitFor(t, "the refused last delivery to be left behind", draining(fake))
		running.stop(t)

		if calls.Load() != 0 {
			t.Fatalf("handler called %d times for a body that does not parse, want 0", calls.Load())
		}
		if got := fake.deleted(); len(got) != 0 {
			t.Fatalf("deleted %v on the last delivery, want nothing: redrive will not repeat it", got)
		}
		// The event itself, which is the report this test is named for and the one
		// an alarm reads: the refusal's own code, the count that made this delivery
		// the last one, and the message id. The job and photo are empty because a
		// body that never parsed names neither — inventing them would be worse
		// than the blank.
		if lines := logged.String(); !strings.Contains(lines, "the dead-letter queue (code=invalid_message, job_key=, photo_id=, receive_count=5, message_id=m1)") {
			t.Fatalf("no dead-letter event was logged for the refused last delivery; log was:\n%s", lines)
		}
	})

	t.Run("a handler that panics is left for redrive and the loop survives", func(t *testing.T) {
		// Without the guard this case takes the whole process down, and an
		// orchestrator restarts it into the same message and the same panic. The
		// panic becomes an ordinary transient failure instead: the message is not
		// acknowledged, so redrive still has it, and the loop carries on.
		fake := &fakeSQS{
			messages: []types.Message{
				message("m1", "rh1", valid, 1),
				message("m2", "rh2", valid, 1),
			},
			attributes: redrivePolicy("5"),
		}
		logged := captureLog(t)
		var calls atomic.Int32
		running := start(t, clientFor(t, fake), func(context.Context, contract.Message, Delivery) error {
			if calls.Add(1) == 1 {
				panic("the handler could not read the result")
			}
			return nil
		})

		// Acknowledging the second message is what says the first did not end the
		// consumer: had it done so, nothing would have come back for m2.
		waitFor(t, "the loop to carry on past the panic", func() bool { return len(fake.deleted()) == 1 })
		running.stop(t)

		if got := fake.deleted(); len(got) != 1 || got[0] != "rh2" {
			t.Fatalf("deleted %v, want exactly [rh2]: a panicking delivery is left for redrive, never acknowledged", got)
		}
		if lines := logged.String(); !strings.Contains(lines, "panic: the handler could not read the result") {
			t.Fatalf("the panic was not logged, so nothing tells an operator what the attempt died of; log was:\n%s", lines)
		}
	})

	t.Run("a decoder that panics is a refusal, and the loop survives", func(t *testing.T) {
		// The decoder is the first code to touch bytes this process did not write,
		// and the consuming goroutine has no recover above it: a panic here ends
		// the process, which a supervisor restarts into the same message and the
		// same panic. So it lands on the guard the handler's panic does — but on
		// the refusal path rather than the handler's, because nothing was applied,
		// nothing may be acknowledged, and a body that broke the decoder names no
		// job to correlate.
		fake := &fakeSQS{
			messages: []types.Message{
				message("m1", "rh1", fixture(t, "result_processing_status.json"), 1),
				message("m2", "rh2", valid, 1),
			},
			attributes: redrivePolicy("5"),
		}
		logged := captureLog(t)
		client := clientFor(t, fake)
		// A decoder that panics where the real one refuses, which is the shape a
		// decoder bug takes: a panic inside the reader rather than a body the
		// contract knows how to reject.
		client.decode = func(body []byte) (contract.Message, error) {
			message, err := contract.DecodeMessage(body)
			if err != nil {
				panic("the decoder could not read the body")
			}
			return message, nil
		}
		var calls atomic.Int32
		var applied atomic.Value
		running := start(t, client, func(_ context.Context, message contract.Message, _ Delivery) error {
			calls.Add(1)
			applied.Store(message.JobKey())
			return nil
		})

		// Acknowledging the second message is what says the panicking body did not
		// end the consumer: had it done so, nothing would have come back for m2.
		waitFor(t, "the loop to carry on past the decoder's panic", func() bool { return len(fake.deleted()) == 1 })
		running.stop(t)

		if got := fake.deleted(); len(got) != 1 || got[0] != "rh2" {
			t.Fatalf("deleted %v, want exactly [rh2]: a body the decoder could not read is left for redrive, never acknowledged", got)
		}
		if calls.Load() != 1 || applied.Load() != validJobKey {
			t.Fatalf("handler called %d times, last handed %v, want one call for %s: a body the decoder panicked on is not a result to apply",
				calls.Load(), applied.Load(), validJobKey)
		}
		// The refusal line, not the transient-failure one: a body that was never
		// read holds nothing to correlate, so what is logged is a bounded code and
		// the delivery's own identity — never the panic's text, which is whatever
		// the decoder happened to be holding when it broke.
		if lines := logged.String(); !strings.Contains(lines, "refused and left for redrive (code="+fallbackCode+", message_id=m1") {
			t.Fatalf("a body the decoder panicked on was not logged as a refusal under a bounded code; log was:\n%s", lines)
		}
		// Which step broke is the one thing the log can say about a panic, and one
		// guard around both steps could not say it.
		if lines := logged.String(); !strings.Contains(lines, "queue: decoding a result: panic:") {
			t.Fatalf("the decoder's panic was not logged against the decode step; log was:\n%s", lines)
		}
	})
}

// ── consuming: the second message type ────────────────────────────────────────

// TestAConsumedPresenceFollowsTheSameRule covers the presence side of the
// results queue. The transport acts on none of the difference between the two
// types — which arm of the envelope a body filled is the handler's business —
// so every decision a result is put through has to be reached by a presence too,
// and the lines that report them have to carry what a presence can truthfully
// say about itself.
func TestAConsumedPresenceFollowsTheSameRule(t *testing.T) {
	presence := fixture(t, "presence_valid.json")

	// The photo the fixture names. It is what a presence's log lines correlate
	// by, where a result's carry the job_key beside it.
	const presencePhotoID = "b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d"

	t.Run("a presence is delivered to the handler and acknowledged", func(t *testing.T) {
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", presence, 1)},
			attributes: redrivePolicy("5"),
		}
		var calls atomic.Int32
		var delivered atomic.Value
		running := start(t, clientFor(t, fake), func(_ context.Context, message contract.Message, _ Delivery) error {
			calls.Add(1)
			delivered.Store(message)
			return nil
		})

		waitFor(t, "the message to be acknowledged", func() bool { return len(fake.deleted()) == 1 })
		running.stop(t)

		if got := fake.deleted(); len(got) != 1 || got[0] != "rh1" {
			t.Fatalf("deleted %v, want exactly [rh1]", got)
		}
		if calls.Load() != 1 {
			t.Fatalf("handler called %d times, want 1", calls.Load())
		}
		// What the handler was handed, and never a result read out of a presence
		// body: the arm is the whole of what tells a handler which of the queue's
		// two messages it holds. The photo id is answered for either type — every
		// line on the path to a photo correlates by it — while the job_key is empty,
		// which is the truthful answer rather than a missing one: a presence answers
		// no job, and it must never reach the ledger, which is keyed by exactly that
		// string.
		got, ok := delivered.Load().(contract.Message)
		if !ok {
			t.Fatal("the handler was never handed a message")
		}
		if got.Presence == nil || got.Result != nil {
			t.Fatalf("handler was handed %+v, want the presence arm and no result", got)
		}
		if got.Kind() != contract.MessageTypePresence {
			t.Fatalf("handler was handed a %q, want a %q", got.Kind(), contract.MessageTypePresence)
		}
		if got.JobKey() != "" {
			t.Fatalf("a presence reported job_key %q, want none: there is no job for it to answer", got.JobKey())
		}
		if got.PhotoID().String() != presencePhotoID {
			t.Fatalf("handler was handed photo %s, want %s", got.PhotoID(), presencePhotoID)
		}
	})

	t.Run("a permanent refusal from a presence handler is acknowledged", func(t *testing.T) {
		// The same polarity rule a result is held to: a refusal that cannot
		// succeed on a retry is done with, and the message is deleted whatever the
		// delivery count says.
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", presence, 2)},
			attributes: redrivePolicy("5"),
		}
		var calls atomic.Int32
		permanent := &contract.Error{Code: "unknown_photo", Permanent: true}
		running := start(t, clientFor(t, fake), handleReturning(permanent, &calls))

		waitFor(t, "the message to be acknowledged", func() bool { return len(fake.deleted()) == 1 })
		running.stop(t)

		if got := fake.deleted(); len(got) != 1 || got[0] != "rh1" {
			t.Fatalf("deleted %v, want exactly [rh1]", got)
		}
	})

	t.Run("a transient refusal from a presence handler is left for redelivery", func(t *testing.T) {
		// The arm the service wires today returns exactly this, because the
		// presence applier is a task of its own. A transient failure keeps the
		// message on the queue, where redrive decides and an operator can watch it
		// accumulate — while a permanent refusal would acknowledge and delete it,
		// which is the one way a match this service could still store would be lost
		// with nothing to show for it.
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", presence, 1)},
			attributes: redrivePolicy("5"),
		}
		logged := captureLog(t)
		var calls atomic.Int32
		running := start(t, clientFor(t, fake), handleReturning(errors.New("no applier for a presence yet"), &calls))

		waitFor(t, "the transient failure to be left behind", draining(fake))
		running.stop(t)

		if calls.Load() != 1 {
			t.Fatalf("handler called %d times, want 1", calls.Load())
		}
		if got := fake.deleted(); len(got) != 0 {
			t.Fatalf("deleted %v after a transient failure, want nothing", got)
		}
		// The rule the result path follows, for the same reason: the failure is
		// named by its type and never by its text, which was raised underneath this
		// service and can carry caller data of any shape.
		if lines := logged.String(); strings.Contains(lines, "no applier for a presence yet") {
			t.Fatalf("the failure's own text reached the log; log was:\n%s", lines)
		}
	})

	t.Run("a presence at the redrive limit is a dead-letter event", func(t *testing.T) {
		// The same event a result draws, with the two fields a presence can fill:
		// an empty job_key, which is the truthful answer since there is no job, and
		// the photo it names. Without the line a presence given up on reaches
		// nobody — the message leaves for the dead-letter queue and this is the only
		// thing that says so.
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", presence, 5)},
			attributes: redrivePolicy("5"),
		}
		logged := captureLog(t)
		var calls atomic.Int32
		running := start(t, clientFor(t, fake), handleReturning(errors.New("no applier for a presence yet"), &calls))

		waitFor(t, "the last delivery to be left behind", draining(fake))
		running.stop(t)

		if calls.Load() != 1 {
			t.Fatalf("handler called %d times, want 1", calls.Load())
		}
		if got := fake.deleted(); len(got) != 0 {
			t.Fatalf("deleted %v on the last delivery, want nothing: redrive will not repeat it", got)
		}
		if lines := logged.String(); !strings.Contains(lines, "going to the dead-letter queue (code=*errors.errorString, job_key=, photo_id="+presencePhotoID+", receive_count=5, message_id=m1)") {
			t.Fatalf("no dead-letter event was logged for a presence at the redrive limit; log was:\n%s", lines)
		}
	})
}

// ── consuming: reading the redrive policy ─────────────────────────────────────

func TestMaxReceiveCount(t *testing.T) {
	cases := []struct {
		name   string
		policy string
		want   int
		wantOK bool
	}{
		{
			name:   "aws renders the maximum as a string",
			policy: `{"deadLetterTargetArn":"arn:aws:sqs:us-east-1:000000000000:results-dlq","maxReceiveCount":"5"}`,
			want:   5,
			wantOK: true,
		},
		{
			name:   "other tooling writes it as a number",
			policy: `{"deadLetterTargetArn":"arn:aws:sqs:us-east-1:000000000000:results-dlq","maxReceiveCount":5}`,
			want:   5,
			wantOK: true,
		},
		{
			name:   "the rest of the policy does not matter",
			policy: `{"maxReceiveCount":"1"}`,
			want:   1,
			wantOK: true,
		},
		{name: "no policy at all", policy: "", wantOK: false},
		{name: "not json", policy: `not a policy`, wantOK: false},
		{name: "a json scalar", policy: `"5"`, wantOK: false},
		{name: "null", policy: `null`, wantOK: false},
		{name: "no maximum in it", policy: `{"deadLetterTargetArn":"arn:aws:sqs:us-east-1:1:dlq"}`, wantOK: false},
		{name: "a maximum of null", policy: `{"maxReceiveCount":null}`, wantOK: false},
		{name: "a maximum of zero", policy: `{"maxReceiveCount":"0"}`, wantOK: false},
		{name: "a negative maximum", policy: `{"maxReceiveCount":"-1"}`, wantOK: false},
		{name: "a maximum that is not a number at all", policy: `{"maxReceiveCount":"many"}`, wantOK: false},
		{name: "a maximum that is a fraction", policy: `{"maxReceiveCount":"2.5"}`, wantOK: false},
		{name: "a maximum that is a bool", policy: `{"maxReceiveCount":true}`, wantOK: false},
		{name: "a maximum too large to be a count", policy: `{"maxReceiveCount":"99999999999999999999"}`, wantOK: false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			count, ok := maxReceiveCount(testCase.policy)
			if ok != testCase.wantOK {
				t.Fatalf("maxReceiveCount(%s) understood = %v, want %v", testCase.policy, ok, testCase.wantOK)
			}
			if count != testCase.want {
				t.Fatalf("maxReceiveCount(%s) = %d, want %d", testCase.policy, count, testCase.want)
			}
		})
	}
}

func TestRedrivePolicyIsReadFromTheQueue(t *testing.T) {
	valid := fixture(t, "result_valid.json")

	// A permanent failure is what makes the last-delivery rule observable. It is
	// the one polarity a delivery is acknowledged for, so "the message was
	// deleted" says the delivery was *not* read as the redrive's last — while a
	// success is deleted whatever the count, and would prove nothing about the
	// policy it was supposed to be testing.
	permanent := &contract.Error{Code: "invalid_message", Permanent: true}

	t.Run("a success is acknowledged even on the delivery redrive will not repeat", func(t *testing.T) {
		// The redrive limit is a rule about failures: contracts.md excepts one
		// delivery from the delete "in either polarity", and the polarities it
		// names are permanent and transient failure. Applying a result is
		// durable, so deleting it loses nothing — while keeping it would file a
		// successful message in the dead-letter queue, which is where an operator
		// looks for poison and would now find noise.
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", valid, 9)},
			attributes: redrivePolicy("9"),
		}
		var calls atomic.Int32
		running := start(t, clientFor(t, fake), handleReturning(nil, &calls))

		waitFor(t, "the message to be acknowledged", func() bool { return len(fake.deleted()) == 1 })
		running.stop(t)

		if got := fake.deleted(); len(got) != 1 || got[0] != "rh1" {
			t.Fatalf("deleted %v, want [rh1]", got)
		}
	})

	t.Run("a policy that cannot be read leaves the last delivery unknown", func(t *testing.T) {
		// The count is never treated as the maximum when the policy is
		// unreadable: giving up on a delivery redrive was still going to repeat
		// drops a message, and that is the mistake this rule exists to avoid.
		fake := &fakeSQS{
			messages:     []types.Message{message("m1", "rh1", valid, 9)},
			attributeErr: errors.New("access denied"),
		}
		var calls atomic.Int32
		running := start(t, clientFor(t, fake), handleReturning(permanent, &calls))

		waitFor(t, "the message to be acknowledged", func() bool { return len(fake.deleted()) == 1 })
		running.stop(t)

		if got := fake.deleted(); len(got) != 1 || got[0] != "rh1" {
			t.Fatalf("deleted %v, want exactly [rh1]", got)
		}
	})

	t.Run("a policy that does not parse is no policy", func(t *testing.T) {
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", valid, 9)},
			attributes: map[string]string{string(types.QueueAttributeNameRedrivePolicy): "not a policy"},
		}
		var calls atomic.Int32
		running := start(t, clientFor(t, fake), handleReturning(permanent, &calls))

		waitFor(t, "the message to be acknowledged", func() bool { return len(fake.deleted()) == 1 })
		running.stop(t)

		if got := fake.deleted(); len(got) != 1 || got[0] != "rh1" {
			t.Fatalf("deleted %v, want exactly [rh1]", got)
		}
	})

	t.Run("a message with no receive count is never the last delivery", func(t *testing.T) {
		fake := &fakeSQS{
			messages: []types.Message{{
				MessageId:     aws.String("m1"),
				ReceiptHandle: aws.String("rh1"),
				Body:          aws.String(valid),
			}},
			attributes: redrivePolicy("1"),
		}
		var calls atomic.Int32
		running := start(t, clientFor(t, fake), handleReturning(permanent, &calls))

		waitFor(t, "the message to be acknowledged", func() bool { return len(fake.deleted()) == 1 })
		running.stop(t)

		if got := fake.deleted(); len(got) != 1 || got[0] != "rh1" {
			t.Fatalf("deleted %v, want exactly [rh1]: an unknown count is not the last delivery", got)
		}
	})
}

func TestResolveRedriveReadsThePolicyOnce(t *testing.T) {
	// The policy changes when someone reconfigures the queue, not between
	// messages, so the answer is kept rather than asked for again: a second read
	// would be a round trip on the hot path for an answer that has not changed.
	// The queue here answers differently the second time, which a client that
	// asked it again would take.
	fake := &fakeSQS{attributes: redrivePolicy("5")}
	client := clientFor(t, fake)

	client.resolveRedrive(context.Background())
	if !client.isLastDelivery(Delivery{ReceiveCount: 5}) {
		t.Fatal("the fifth delivery is not the last one after reading a maximum of five")
	}

	// The queue now answers with a lower maximum: a client that asked it again
	// would give up on the third delivery, and one that kept its first answer
	// still holds all five. The write takes the fake's lock like every other
	// access to it, so the double keeps one locking rule rather than two.
	fake.mu.Lock()
	fake.attributes = redrivePolicy("3")
	fake.mu.Unlock()

	client.resolveRedrive(context.Background())

	if !client.isLastDelivery(Delivery{ReceiveCount: 5}) {
		t.Fatal("the fifth delivery is no longer the last one, want the first answer to stand")
	}
	if client.isLastDelivery(Delivery{ReceiveCount: 3}) {
		t.Fatal("the policy was read a second time, want the first answer to stand")
	}
}

// ── the receive request ───────────────────────────────────────────────────────

func TestReceiveAsksForTheReceiveCount(t *testing.T) {
	// The last-delivery rule is only as good as the attribute it reads; a
	// request that does not ask for ApproximateReceiveCount silently makes every
	// delivery a first one, and the dead-letter event never fires.
	fake := &recordingSQS{}
	client, err := newWithAPI(settings(), fake)
	if err != nil {
		t.Fatalf("newWithAPI: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = client.ConsumeResults(ctx, handleReturning(nil, new(atomic.Int32)))
	}()

	waitFor(t, "a receive call", func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return fake.received != nil
	})
	cancel()
	<-done

	fake.mu.Lock()
	defer fake.mu.Unlock()

	request := fake.received
	wanted := string(types.MessageSystemAttributeNameApproximateReceiveCount)
	if !containsNames(request.MessageSystemAttributeNames, wanted) {
		t.Fatalf("the receive did not ask for %s by its current name: %v", wanted, request.MessageSystemAttributeNames)
	}
	if !containsQueueNames(request.AttributeNames, wanted) {
		t.Fatalf("the receive did not ask for %s by its superseded name: %v", wanted, request.AttributeNames)
	}
	// MaxNumberOfMessages is one rather than the configured value: this loop
	// handles each message to completion before taking the next, so asking for a
	// batch would start every message's visibility countdown at once and have the
	// later ones redelivered while their first copy was still in flight.
	if request.WaitTimeSeconds != 20 || request.MaxNumberOfMessages != 1 || request.VisibilityTimeout != 60 {
		t.Fatalf("the receive carried wait=%d max=%d visibility=%d, want 20/1/60 — one message per receive, because the loop handles them one at a time",
			request.WaitTimeSeconds, request.MaxNumberOfMessages, request.VisibilityTimeout)
	}
}

// recordingSQS keeps the request it was handed, so a test can assert what the
// loop asks the queue for rather than only what it does with the answer.
type recordingSQS struct {
	mu       sync.Mutex
	received *sqs.ReceiveMessageInput
}

func (f *recordingSQS) SendMessage(context.Context, *sqs.SendMessageInput, ...func(*sqs.Options)) (*sqs.SendMessageOutput, error) {
	return &sqs.SendMessageOutput{}, nil
}

func (f *recordingSQS) ReceiveMessage(ctx context.Context, params *sqs.ReceiveMessageInput, _ ...func(*sqs.Options)) (*sqs.ReceiveMessageOutput, error) {
	f.mu.Lock()
	if f.received == nil {
		f.received = params
	}
	f.mu.Unlock()

	select {
	case <-ctx.Done():
	case <-time.After(idlePoll):
	}
	return &sqs.ReceiveMessageOutput{}, nil
}

func (f *recordingSQS) DeleteMessage(context.Context, *sqs.DeleteMessageInput, ...func(*sqs.Options)) (*sqs.DeleteMessageOutput, error) {
	return &sqs.DeleteMessageOutput{}, nil
}

func (f *recordingSQS) GetQueueAttributes(context.Context, *sqs.GetQueueAttributesInput, ...func(*sqs.Options)) (*sqs.GetQueueAttributesOutput, error) {
	return &sqs.GetQueueAttributesOutput{}, nil
}

// ── naming a failure ──────────────────────────────────────────────────────────

func TestOutcomeOf(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{name: "no failure at all", want: "applied"},
		{
			// The code is one of the contract's two fixed strings, so it is
			// bounded by construction and is what an operator greps for.
			name: "a permanent refusal names its own code",
			err:  &contract.Error{Code: "unreadable_image", Permanent: true},
			want: "unreadable_image",
		},
		{
			// A permanent failure that is not a refusal has no code, and the line
			// still has to say the message was given up on rather than retried.
			name: "a permanent failure with no code",
			err:  &contract.Error{Permanent: true},
			want: "permanent_error",
		},
		{
			// The type, and never the text: the error underneath this service can
			// carry a signed URL or a user id, and a log is not where either
			// belongs. The deepest cause is the one that names the dependency —
			// every error this service builds is a *fmt.wrapError, which names
			// nothing.
			name: "a transient failure is named by its deepest type",
			err:  fmt.Errorf("queue: apply: %w", errors.New("dial tcp: connection refused")),
			want: "*errors.errorString",
		},
		{
			// A refusal that is not permanent is transient by the contract's own
			// rule, so its code would be misleading on a redelivery line.
			name: "a transient refusal is named by its type, not its code",
			err:  &contract.Error{Code: "invalid_message"},
			want: "*contract.Error",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := outcomeOf(testCase.err); got != testCase.want {
				t.Fatalf("outcomeOf(%v) = %q, want %q", testCase.err, got, testCase.want)
			}
		})
	}
}

// ── waiting ───────────────────────────────────────────────────────────────────

func TestSleep(t *testing.T) {
	t.Run("it waits out the duration", func(t *testing.T) {
		if err := sleep(context.Background(), time.Millisecond); err != nil {
			t.Fatalf("sleep returned %v once its timer fired, want nil", err)
		}
	})

	t.Run("a cancelled context ends the wait", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		// An hour, because the wait is what this test refuses to pay: a sleep that
		// only answered its timer would hang here rather than return.
		if err := sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
			t.Fatalf("sleep returned %v, want context.Canceled", err)
		}
	})
}

// ── small helpers ─────────────────────────────────────────────────────────────

func containsNames(names []types.MessageSystemAttributeName, want string) bool {
	for _, name := range names {
		if string(name) == want {
			return true
		}
	}
	return false
}

func containsQueueNames(names []types.QueueAttributeName, want string) bool {
	for _, name := range names {
		if string(name) == want {
			return true
		}
	}
	return false
}
