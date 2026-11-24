// Package queue is this service's SQS transport: the queue it publishes photo
// jobs to, the queue it consumes the peer's results from, and the rule that
// decides whether a message is finished with.
//
// Publishing is at-least-once and deliberately so. A send that times out may
// still have landed, so the job is encoded once, sent once, and a failure is
// returned rather than retried here — the peer deduplicates by job_key, so a
// caller may retry and a duplicate is safe.
//
// Consuming is where the failure taxonomy lives, and the whole of it is about
// not losing a photo quietly:
//
//   - A body that does not parse is not a message at all. Either type carries
//     event_id and photo_id as required fields, so a body that failed validation
//     holds none of them in a form this service may trust: there is nothing to
//     correlate and nobody to tell. Nothing is published, the message is not
//     deleted, and its bounded code is logged while the message stays for
//     redrive.
//   - A body that parses and is applied, or whose handler returns a permanent
//     *contract.Error, is acknowledged — the message is done with.
//   - A transient failure is left on the queue. Redrive decides what happens
//     next, not this package.
//
// One delivery is excepted from every delete: the one whose receive count has
// reached the queue's redrive maxReceiveCount. SQS will not deliver it again,
// so a failure on it can never be retried, and acknowledging it would drop the
// message with nothing to show for it. It is left where redrive will collect
// it, and the delivery is logged as a dead-letter event — the one outcome no
// other part of the system reports, and the line an alarm is built on.
//
// That maximum is read from the queue's own RedrivePolicy rather than from
// configuration, because the queue is what actually decides: a configured value
// that disagreed with it would make the "last delivery" test wrong in the
// direction that loses messages. A queue with no usable policy has no last
// delivery at all, which is warned about loudly at startup — a poison message
// then circulates until the queue's retention expires and nothing ever reaches
// a dead-letter queue.
//
// Nothing here logs a message body: a result carries user ids and a job carries
// object keys, and a log is not where either belongs.
package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/contract"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/utils"
)

// The bound SQS itself puts on a long poll. A value outside it is refused here
// rather than by the service, so a typo in configuration is a startup failure
// with a name rather than a rejected poll in a loop. Zero is refused too: it
// turns long polling off, and an idle queue then answers instantly with nothing.
const maxWaitSeconds = 20

// How long the loop waits after a failed receive before trying again. The first
// failure costs a second and each further one doubles, up to the cap; a
// successful receive resets it. Without this an unreachable queue would be
// polled as fast as the network allows, which is a hot loop and a flood of
// identical log lines rather than a service waiting for its dependency.
const (
	receiveBackoff    = time.Second
	maxReceiveBackoff = 30 * time.Second
)

// fallbackCode is what an unparseable body is logged and counted under when the
// refusal does not name a code of its own. contract.DecodeMessage always returns
// a *contract.Error, so this is a guard rather than a path — but a nil code in
// a log line would make an operator's grep miss exactly the message that
// needed finding.
const fallbackCode = "invalid_message"

// Settings is everything the queues need, handed in rather than read from the
// environment so the package stays testable and the config layer stays the only
// place that reads env vars.
type Settings struct {
	Endpoint          string        // SQS_ENDPOINT_URL; empty means the AWS default chain
	Region            string        // SQS_REGION
	JobQueueURL       string        // SQS_JOB_QUEUE_URL
	ResultsQueueURL   string        // SQS_RESULTS_QUEUE_URL
	WaitTimeSeconds   int           // 1..20 — long polling
	VisibilityTimeout time.Duration // how long a received message stays hidden
}

// validate refuses settings the service cannot run on, naming the setting at
// fault. It is a separate method so that both constructors apply the same rules
// and a test can build a client for behaviour without a network.
func (s Settings) validate() error {
	switch {
	case s.JobQueueURL == "":
		return errors.New("queue: job queue URL is required")
	case s.ResultsQueueURL == "":
		return errors.New("queue: results queue URL is required")
	case s.Region == "":
		return errors.New("queue: region is required")
	case s.WaitTimeSeconds < 1 || s.WaitTimeSeconds > maxWaitSeconds:
		return fmt.Errorf("queue: wait time seconds must be between 1 and %d, got %d",
			maxWaitSeconds, s.WaitTimeSeconds)
	case s.VisibilityTimeout <= 0:
		return errors.New("queue: visibility timeout must be positive")
	}
	return nil
}

// Delivery describes how a message arrived, which is what tells the consumer
// whether this is the last attempt redrive will make.
//
// ReceiveCount is SQS's ApproximateReceiveCount. It is approximate in name and
// exact enough in use: the queue moves the message to the dead-letter queue on
// the delivery after this one reaches the maximum, so a count that has got
// there is the last this service will see. A count the service did not report
// reads as zero, and zero is never the last delivery — guessing upward would
// turn a delivery redrive was still going to repeat into one that was given up
// on.
type Delivery struct {
	MessageID     string
	ReceiptHandle string
	ReceiveCount  int
}

// ResultHandler applies one message off the results queue. Returning nil means
// it was applied; a *contract.Error with Permanent set means it can never be
// applied; anything else is transient and the message must be redelivered.
//
// The message is whichever of the queue's two types its body declared — a result
// or a presence — and the transport acts on none of that difference: both are
// deliveries this package acknowledges or leaves for redrive by the same rule,
// and only the handler knows what applying one means.
//
// The delivery is passed in because the handler is the only thing that knows
// what to do with a message on its last attempt — the taxonomy above says what
// the outcome means, not what should be published for it.
type ResultHandler func(ctx context.Context, message contract.Message, delivery Delivery) error

// sqsAPI is the four calls this package makes, and nothing else. It exists so a
// test can drive the loop with a hand-written double: the SDK client is a
// concrete type whose methods each take an options variadic, which makes it
// unpleasant to fake directly and impossible to reason about without a network.
// *sqs.Client satisfies it, which is asserted below.
type sqsAPI interface {
	SendMessage(ctx context.Context, params *sqs.SendMessageInput, optFns ...func(*sqs.Options)) (*sqs.SendMessageOutput, error)
	ReceiveMessage(ctx context.Context, params *sqs.ReceiveMessageInput, optFns ...func(*sqs.Options)) (*sqs.ReceiveMessageOutput, error)
	DeleteMessage(ctx context.Context, params *sqs.DeleteMessageInput, optFns ...func(*sqs.Options)) (*sqs.DeleteMessageOutput, error)
	GetQueueAttributes(ctx context.Context, params *sqs.GetQueueAttributesInput, optFns ...func(*sqs.Options)) (*sqs.GetQueueAttributesOutput, error)
}

// The assertion makes a signature drift between this interface and the SDK a
// compile error rather than a surprise at the call site.
var _ sqsAPI = (*sqs.Client)(nil)

// Client is a connection to the two queues.
type Client struct {
	api sqsAPI

	// decode reads one message body as the envelope of the type it declares. It
	// is contract.DecodeMessage everywhere but in a test, which hands in a decoder
	// that panics: no body in hand makes the real decoder panic — finding one is
	// what internal/contract's fuzzer is for — and the guard readMessage puts
	// around this step is what stands between bytes this process did not write and
	// a process that dies on them, so it is not left untested until such a body
	// turns up.
	decode func([]byte) (contract.Message, error)

	jobQueueURL     string
	resultsQueueURL string
	waitTimeSeconds int32
	visibility      int32

	// mu guards the redrive policy, which New resolves and a consumer may
	// resolve again if that first read failed.
	mu              sync.Mutex
	redriveResolved bool
	maxReceiveCount int
	redriveBounded  bool
}

/*
New builds a client from settings.

The redrive policy of the results queue is read here, at startup, so that an
operator learns from the first lines of the log whether the queue can move a
poison message anywhere. A read that fails is not fatal and is not cached: the
consumer tries once more when it starts, and until it succeeds no delivery is
treated as the last one.

Args:

	ctx (context.Context): Context for the AWS config load and the policy read
	settings (Settings): Endpoints, queue URLs and receive tuning

Returns:

	*Client: Ready client
	error: Validation or credential-chain error
*/
func New(ctx context.Context, settings Settings) (*Client, error) {
	if err := settings.validate(); err != nil {
		return nil, err
	}

	// The credential chain alone: deployment supplies credentials the standard
	// way, and local development reaches LocalStack through the same AWS_*
	// variables every other SDK client here uses.
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(settings.Region))
	if err != nil {
		return nil, fmt.Errorf("queue: load AWS config: %w", err)
	}

	api := sqs.NewFromConfig(cfg, func(o *sqs.Options) {
		if settings.Endpoint != "" {
			o.BaseEndpoint = aws.String(settings.Endpoint)
		}
	})

	client, err := newWithAPI(settings, api)
	if err != nil {
		return nil, err
	}
	client.resolveRedrive(ctx)
	return client, nil
}

// newWithAPI is New with the transport handed in, so that a test can drive the
// loop against a double without a network. It performs no I/O of its own.
func newWithAPI(settings Settings, api sqsAPI) (*Client, error) {
	if err := settings.validate(); err != nil {
		return nil, err
	}
	return &Client{
		api:             api,
		decode:          contract.DecodeMessage,
		jobQueueURL:     settings.JobQueueURL,
		resultsQueueURL: settings.ResultsQueueURL,
		waitTimeSeconds: int32(settings.WaitTimeSeconds),
		visibility:      int32(settings.VisibilityTimeout / time.Second),
	}, nil
}

/*
PublishJob enqueues one job. It is called after the object is confirmed and the
row is committed, never before.

Encoding goes through contract.EncodeJob, which reads its own output back
through the contract's parser first: a job whose bucket carries a signed URL is
refused here rather than on the far side of the queue, where the failure would
be somebody else's to diagnose.

The send is not deduplicated and is not retried here. Publishing is
at-least-once, the peer acknowledges a job_key it has already recorded, and a
retry after a timeout that had in fact landed is therefore safe — so a failure
is reported to the caller rather than guessed at.

Only the job_key reaches the log. The body carries an object key and the
recipient's ids, and a log is not where either belongs.

Args:

	ctx (context.Context): Context for the send
	job (contract.Job): The job to enqueue

Returns:

	error: An encoding refusal, or the send failure wrapped with its queue
*/
func (c *Client) PublishJob(ctx context.Context, job contract.Job) error {
	body, err := contract.EncodeJob(job)
	if err != nil {
		return fmt.Errorf("queue: publish job %s: encode: %w", job.JobKey, err)
	}

	out, err := c.api.SendMessage(ctx, &sqs.SendMessageInput{
		QueueUrl:    aws.String(c.jobQueueURL),
		MessageBody: aws.String(string(body)),
	})
	if err != nil {
		return fmt.Errorf("queue: publish job %s to %s: %w", job.JobKey, c.jobQueueURL, err)
	}

	log.Printf("queue: job published (job_key=%s, message_id=%s)", job.JobKey, aws.ToString(out.MessageId))
	return nil
}

/*
ConsumeResults long-polls the results queue until ctx is cancelled.

One message is handled at a time and to completion before the next is taken: a
handler that is applying a result owns the message's visibility window, and
handling a batch concurrently would need a concurrency bound this package has no
reason to invent. A handler that blocks for longer than the visibility timeout
is a configuration problem — the queue's own timeout is what bounds a delivery,
and this loop does not try to outrun it.

A failed receive does not spin: the loop backs off, doubling from a second up
to a cap, and returns as soon as ctx is done. Cancelling mid-message leaves that
message undeleted — redelivery is always safe, and a delete is the one thing
here that cannot be taken back.

Two details of the receive are worth naming. The ApproximateReceiveCount
attribute is requested by both the current and the superseded parameter name:
the SDK documents MessageSystemAttributeNames as the current spelling, but
LocalStack 3.0 answers Attributes only when AttributeNames is given, and real
SQS honours both — verified against the installed SDK and against a running
LocalStack, because a count that silently never arrives is a dead-letter event
that silently never fires.

Args:

	ctx (context.Context): Cancelling it stops the loop and returns
	handle (ResultHandler): Applies one message off the results queue

Returns:

	error: ctx.Err() when the context was cancelled, or a misconfigured call
*/
func (c *Client) ConsumeResults(ctx context.Context, handle ResultHandler) error {
	if handle == nil {
		return errors.New("queue: consume results: a handler is required")
	}

	// The policy was read at startup; this is the retry for a read that failed
	// then. It is a no-op once one has succeeded.
	c.resolveRedrive(ctx)

	backoff := receiveBackoff
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		// One message per receive, because this loop handles them one at a time.
		// Asking for ten starts every message's visibility countdown at the same
		// instant while nine of them wait their turn, so a slow handler has the
		// later ones redelivered — to this replica or another — while their first
		// copy is still in flight, and each expiry is counted as a failed attempt
		// against the redrive maximum.
		out, err := c.api.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{
			QueueUrl:            aws.String(c.resultsQueueURL),
			MaxNumberOfMessages: 1,
			WaitTimeSeconds:     c.waitTimeSeconds,
			VisibilityTimeout:   c.visibility,
			// Both spellings, for the reason the method comment gives. The
			// deprecated one is deprecated at compile time, not at the service.
			MessageSystemAttributeNames: []types.MessageSystemAttributeName{
				types.MessageSystemAttributeNameApproximateReceiveCount,
			},
			AttributeNames: []types.QueueAttributeName{
				types.QueueAttributeName(types.MessageSystemAttributeNameApproximateReceiveCount),
			},
		})
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			log.Printf("queue: receiving from the results queue failed: %v; retrying in %s", err, backoff)
			if err := sleep(ctx, backoff); err != nil {
				return err
			}
			backoff = min(backoff*2, maxReceiveBackoff)
			continue
		}
		backoff = receiveBackoff

		for _, message := range out.Messages {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			c.applyResult(ctx, message, handle)
		}
	}
}

// applyResult runs one delivery off the results queue to its decision: publish
// nothing and keep it, apply it and acknowledge it, or leave it for redrive.
func (c *Client) applyResult(ctx context.Context, raw types.Message, handle ResultHandler) {
	delivery := Delivery{
		MessageID:     aws.ToString(raw.MessageId),
		ReceiptHandle: aws.ToString(raw.ReceiptHandle),
		ReceiveCount:  receiveCount(raw.Attributes),
	}

	message, err := c.readMessage(aws.ToString(raw.Body))
	if err != nil {
		// A body that never parsed holds none of the ids a message is correlated
		// by, so there is nothing to correlate and nobody to tell. The refusal's own
		// code is bounded by construction — a field name and a version echo, or the
		// fallback when a decoder panicked before it could name anything — so this is
		// the one failure whose shape may reach a log, and the message is left where
		// redrive can collect it.
		code := refusalCode(err)
		log.Printf("queue: a result was refused and left for redrive (code=%s, message_id=%s, receive_count=%d)",
			code, delivery.MessageID, delivery.ReceiveCount)
		c.noteIfLastDelivery(delivery, code, "", "")
		return
	}

	// Guarded per message rather than around the consuming goroutine. A handler
	// that panics on one message must not end the consumer — a goroutine that
	// exits leaves the service answering /healthz while processing nothing — and
	// it must not take the process down either. The panic becomes an ordinary
	// error here, so everything below treats it as one: not permanent, so the
	// message is redelivered and eventually dead-lettered rather than lost.
	handleErr := utils.Guard("queue: applying a result", func() error {
		return handle(ctx, message, delivery)
	})
	outcome := outcomeOf(handleErr)

	// A success is acknowledged whatever the delivery count.
	//
	// The redrive limit is a rule about failures: contracts.md excepts one
	// delivery from the delete "in either polarity", and the two polarities it
	// names are permanent failure and transient failure. Applying a message is
	// durable — the matches are stored and the photo has moved — so deleting it
	// loses nothing, while keeping it would file a successful message in the
	// dead-letter queue, which is where an operator looks for poison and would
	// now find noise.
	if handleErr == nil {
		log.Printf("queue: a result was applied and acknowledged (job_key=%s, photo_id=%s, receive_count=%d)",
			message.JobKey(), message.PhotoID(), delivery.ReceiveCount)
		c.delete(ctx, delivery)
		return
	}

	// From here the message could not be applied. The delivery redrive will not
	// repeat is never acknowledged: acknowledging it would drop the message with
	// nothing to show for it, and leaving it hands the payload to the dead-letter
	// queue, which is the only place an operator can see it.
	if c.isLastDelivery(delivery) {
		log.Printf("queue: a delivery at the redrive limit is going to the dead-letter queue (code=%s, job_key=%s, photo_id=%s, receive_count=%d, message_id=%s)",
			outcome, message.JobKey(), message.PhotoID(), delivery.ReceiveCount, delivery.MessageID)
		return
	}

	if isPermanent(handleErr) {
		log.Printf("queue: a result can never be applied and was acknowledged (code=%s, job_key=%s, photo_id=%s, receive_count=%d)",
			outcome, message.JobKey(), message.PhotoID(), delivery.ReceiveCount)
		c.delete(ctx, delivery)
		return
	}

	// Transient: redrive decides, not this package. The error's text is not
	// logged — it was raised underneath this service and carries caller text of
	// any shape — only its type and the job it belonged to.
	log.Printf("queue: a result could not be applied and is left for redelivery (type=%s, job_key=%s, photo_id=%s, receive_count=%d)",
		outcome, message.JobKey(), message.PhotoID(), delivery.ReceiveCount)
}

// readMessage reads one message body off the results queue, as the envelope of
// whichever of its two types the body declared, with the decoder under the guard
// the handler already sits behind. A body that was not read comes back zeroed,
// and the error is the contract's refusal or the guard's panic.
//
// The body is bytes this process did not write and the decoder is the first
// thing to touch them, so the guard has to start here rather than at the
// handler: the consuming goroutine has no recover of its own, and a panic in
// code that reads an outside body takes the whole process down — which an
// orchestrator restarts into the same message and the same panic. Where the
// handler's guard keeps one message from ending the consumer, this one keeps a
// message from ending the service.
//
// A panic takes the refusal path rather than the handler's, because that is what
// it is: nothing was applied, so nothing may be acknowledged and the message
// belongs where redrive can collect it. It also arrives carrying no contract
// code, which is what the refusal line logs — a panic value is whatever the
// decoder happened to be holding when it broke, and the reason a message was
// refused is a bounded code.
func (c *Client) readMessage(body string) (contract.Message, error) {
	var message contract.Message
	err := utils.Guard("queue: decoding a result", func() error {
		decoded, err := c.decode([]byte(body))
		message = decoded
		return err
	})
	return message, err
}

// delete acknowledges one message, or reports that the queue would not take it.
//
// A refusal costs one redelivery and nothing else: whatever the handler did is
// already durable, and the next delivery is recognised by the peer's job_key. A
// cancelled context stops the delete instead, because a message this service
// has not finished with must not be acknowledged — and a finished message that
// comes back is a duplicate, which the contract says both sides tolerate.
func (c *Client) delete(ctx context.Context, delivery Delivery) {
	if ctx.Err() != nil {
		log.Printf("queue: a result was applied but the poll was stopping, so the message was left for redelivery (message_id=%s)",
			delivery.MessageID)
		return
	}

	if _, err := c.api.DeleteMessage(ctx, &sqs.DeleteMessageInput{
		QueueUrl:      aws.String(c.resultsQueueURL),
		ReceiptHandle: aws.String(delivery.ReceiptHandle),
	}); err != nil {
		log.Printf("queue: acknowledging a result failed, so it will be redelivered (message_id=%s): %v",
			delivery.MessageID, err)
	}
}

// resolveRedrive reads the results queue's redrive maxReceiveCount once.
//
// The dead-letter queue is infrastructure-owned, so the number lives on the
// queue rather than in this service's configuration. It is read once and kept,
// because it changes when someone reconfigures the queue and not between
// messages. A read that fails is not cached — the consumer tries once more when
// it starts — and a policy that cannot be read or understood is treated as no
// policy rather than as a maximum of one: guessing downward would give up on a
// delivery redrive was still going to repeat.
//
// The policy itself is never echoed. It carries a queue ARN, and a value this
// function merely failed to understand is not one to print.
func (c *Client) resolveRedrive(ctx context.Context) {
	c.mu.Lock()
	resolved := c.redriveResolved
	c.mu.Unlock()
	if resolved {
		return
	}

	out, err := c.api.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{
		QueueUrl:       aws.String(c.resultsQueueURL),
		AttributeNames: []types.QueueAttributeName{types.QueueAttributeNameRedrivePolicy},
	})
	if err != nil {
		log.Printf("queue: reading the results queue's redrive policy failed, so no delivery is known to be the last one yet: %v", err)
		return
	}

	count, bounded := maxReceiveCount(out.Attributes[string(types.QueueAttributeNameRedrivePolicy)])

	c.mu.Lock()
	c.redriveResolved = true
	c.maxReceiveCount = count
	c.redriveBounded = bounded
	c.mu.Unlock()

	if !bounded {
		log.Printf("queue: the results queue has no usable RedrivePolicy, so no delivery is ever the last one: a poison message will be redelivered until the queue's retention expires, nothing will reach a dead-letter queue, and no dead-letter event will ever be logged")
		return
	}
	log.Printf("queue: the results queue moves a message to its dead-letter queue after %d deliveries", count)
}

// isLastDelivery reports whether this is the delivery redrive will not repeat.
// With no policy there is no last delivery, so this is always false.
func (c *Client) isLastDelivery(delivery Delivery) bool {
	c.mu.Lock()
	count, bounded := c.maxReceiveCount, c.redriveBounded
	c.mu.Unlock()

	return bounded && delivery.ReceiveCount >= count
}

// noteIfLastDelivery logs a dead-letter event for a message that nothing else
// is going to happen to.
func (c *Client) noteIfLastDelivery(delivery Delivery, code, jobKey, photoID string) {
	if !c.isLastDelivery(delivery) {
		return
	}
	log.Printf("queue: a delivery at the redrive limit is going to the dead-letter queue (code=%s, job_key=%s, photo_id=%s, receive_count=%d, message_id=%s)",
		code, jobKey, photoID, delivery.ReceiveCount, delivery.MessageID)
}

// maxReceiveCount reads the maximum out of a RedrivePolicy attribute, and
// reports whether it understood one.
//
// AWS renders maxReceiveCount as a string inside the policy's JSON and other
// tooling writes it as a number, so both are accepted here. A missing,
// unparseable or non-positive maximum is no policy at all: a queue that cannot
// say how many times it delivers a message has no last delivery, and a
// maximum of zero or one — the two a careless parse would produce — would give
// up on messages the queue was still going to retry.
func maxReceiveCount(policy string) (int, bool) {
	if policy == "" {
		return 0, false
	}

	decoder := json.NewDecoder(strings.NewReader(policy))
	// A JSON number becomes its own text rather than a float64, so an integer
	// that would not survive the round trip is refused instead of silently
	// rounded, and strconv does the overflow checking.
	decoder.UseNumber()

	var parsed map[string]any
	if err := decoder.Decode(&parsed); err != nil {
		return 0, false
	}

	var text string
	switch value := parsed["maxReceiveCount"].(type) {
	case string:
		text = strings.TrimSpace(value)
	case json.Number:
		text = value.String()
	default:
		// Absent, null, a bool, a list — none of them is a maximum.
		return 0, false
	}

	count, err := strconv.Atoi(text)
	if err != nil || count < 1 {
		return 0, false
	}
	return count, true
}

// receiveCount reads ApproximateReceiveCount off a message, and reads an absent
// or unreadable one as zero. Zero is never the last delivery, which is the safe
// direction: a count this service did not understand must not be the reason a
// message is given up on.
func receiveCount(attributes map[string]string) int {
	count, err := strconv.Atoi(strings.TrimSpace(
		attributes[string(types.MessageSystemAttributeNameApproximateReceiveCount)]))
	if err != nil || count < 0 {
		return 0
	}
	return count
}

// refusalCode names a decode refusal by its code. The code is one of the
// contract's two fixed strings, so it is bounded and safe to log.
func refusalCode(err error) string {
	var contractErr *contract.Error
	if errors.As(err, &contractErr) && contractErr.Code != "" {
		return contractErr.Code
	}
	return fallbackCode
}

// isPermanent reports whether a handler's failure is one that can never be
// applied. Everything else — including a context cancellation the handler
// surfaced, and any error this service did not build — is transient.
func isPermanent(err error) bool {
	var contractErr *contract.Error
	return errors.As(err, &contractErr) && contractErr.Permanent
}

// outcomeOf names a handler's result for a log line: the contract refusal's own
// bounded code when the failure is one, the Go type of anything else, and
// "applied" when there was no failure. An arbitrary error's text never reaches
// a log — it was raised underneath this service and can carry a signed URL or a
// user id — but its type can, and a type is what tells an operator which
// dependency is failing.
func outcomeOf(err error) string {
	switch {
	case err == nil:
		return "applied"
	case isPermanent(err):
		var contractErr *contract.Error
		if errors.As(err, &contractErr) && contractErr.Code != "" {
			return contractErr.Code
		}
		return "permanent_error"
	default:
		// The deepest cause, not the wrapper: fmt.Errorf("%w", ...) makes every
		// error this service builds a *fmt.wrapError, which names no dependency
		// at all — on the line an operator is meant to read it off.
		for errors.Unwrap(err) != nil {
			err = errors.Unwrap(err)
		}
		return fmt.Sprintf("%T", err)
	}
}

// sleep waits for d, or returns as soon as ctx is done.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
