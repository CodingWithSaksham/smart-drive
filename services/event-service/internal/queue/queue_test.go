package queue

import (
	"context"
	"errors"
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
	sends        []string        // body of every SendMessage
	attributes   map[string]string
	receiveErr   error
	sendErr      error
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

func clientFor(t *testing.T, fake *fakeSQS) *Client {
	t.Helper()

	client, err := newWithAPI(settings(), fake)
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
	return `{"schema_version":"1.0",` +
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
	return func(context.Context, contract.Result, Delivery) error {
		calls.Add(1)
		return err
	}
}

// ── publishing ────────────────────────────────────────────────────────────────

func TestPublishJob(t *testing.T) {
	job := contract.Job{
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
		running := start(t, clientFor(t, fake), func(_ context.Context, result contract.Result, _ Delivery) error {
			calls.Add(1)
			status.Store(result.Status)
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
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", fixture(t, "result_processing_status.json"), 1)},
			attributes: redrivePolicy("5"),
		}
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
	})

	t.Run("a permanent failure on the last delivery is left for the dead-letter queue", func(t *testing.T) {
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", valid, 5)},
			attributes: redrivePolicy("5"),
		}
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
	})

	t.Run("a transient failure on the last delivery is left for the dead-letter queue", func(t *testing.T) {
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", valid, 5)},
			attributes: redrivePolicy("5"),
		}
		var calls atomic.Int32
		running := start(t, clientFor(t, fake), handleReturning(errors.New("database is down"), &calls))

		waitFor(t, "the last delivery to be left behind", draining(fake))
		running.stop(t)

		if got := fake.deleted(); len(got) != 0 {
			t.Fatalf("deleted %v on the last delivery, want nothing: redrive will not repeat it", got)
		}
	})

	t.Run("one delivery short of the maximum is still acknowledged", func(t *testing.T) {
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", valid, 4)},
			attributes: redrivePolicy("5"),
		}
		var calls atomic.Int32
		running := start(t, clientFor(t, fake), handleReturning(nil, &calls))

		waitFor(t, "the message to be acknowledged", func() bool { return len(fake.deleted()) == 1 })
		running.stop(t)

		if got := fake.deleted(); len(got) != 1 || got[0] != "rh1" {
			t.Fatalf("deleted %v, want exactly [rh1]", got)
		}
	})

	t.Run("a queue with no redrive policy is unbounded", func(t *testing.T) {
		// No policy means no last delivery, whatever the count says: redrive is
		// not waiting to collect this message, so the normal rule applies.
		fake := &fakeSQS{
			messages: []types.Message{message("m1", "rh1", valid, 1_000_000)},
		}
		var calls atomic.Int32
		running := start(t, clientFor(t, fake), handleReturning(nil, &calls))

		waitFor(t, "the message to be acknowledged", func() bool { return len(fake.deleted()) == 1 })
		running.stop(t)

		if got := fake.deleted(); len(got) != 1 || got[0] != "rh1" {
			t.Fatalf("deleted %v, want exactly [rh1]", got)
		}
	})

	t.Run("a cancelled context stops the loop without acknowledging", func(t *testing.T) {
		fake := &fakeSQS{
			messages:   []types.Message{message("m1", "rh1", valid, 1)},
			attributes: redrivePolicy("5"),
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		running := start(t, clientFor(t, fake), func(context.Context, contract.Result, Delivery) error {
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
