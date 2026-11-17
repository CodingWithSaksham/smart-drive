// Package contract is this service's half of the queue contract: the four
// messages the two queues carry for the photo pipeline and the retroactive
// scan, and nothing else.
//
// The peer's copy of the same contract is
// services/face-recognition/docs/contracts.md, enforced there by
// services/face-recognition/schemas/messages.py and asserted against the
// fixtures in services/face-recognition/schemas/fixtures/ — the same files this
// package's tests read from tests/testdata/contract. This service publishes
// Job and consumes Result and Presence; the peer does the opposite.
//
// Each of those two queues now carries a second type beside the one this service
// exchanges: the peer's API enqueues a scan request when a user registers, and
// the peer answers it with a presence for every photograph that scan found the
// user in, at their closest matching face — the pair the retroactive-matching
// feature adds. So every body names its own type in message_type, which each
// decoder reads after the version and before any field of the message, and a
// body declaring anything but the message that decoder owns is refused by name.
// A body is answered as the type it declares, never as whichever decoder saw it
// first. The results queue carries two types this service consumes, so it is
// read through DecodeMessage, which reads the type and hands the body to the
// decoder that owns it.
//
// Everything arriving from a queue is hostile until it is not: a producer
// running a contract this deployment does not implement, a body that carries
// the photo itself, a signed URL inside a field that is supposed to hold a bare
// name. Every rule here refuses rather than repairs — nothing is defaulted,
// coerced or reshaped — and every refusal names the field that failed and
// carries a code a caller can count, so "the peer is speaking a contract I do
// not know" is distinguishable from "the peer sent me a broken body".
//
// A refusal never carries the body back. A message can hold a base64 image or a
// URL with credentials, and a failure ends up in a log; the only caller text a
// refusal repeats is a field name, cut short, and a schema_version, quoted only
// when it is version-shaped.
package contract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// SchemaVersion is the only version this service speaks. Both messages declare
// it, and it is read before anything else; a body from a contract this
// deployment does not implement is refused as an unknown version rather than
// reported as a list of fields it was never going to have.
const SchemaVersion = "1.0"

// The four message types, and the two this service's messages are.
//
// Each queue carries two. The job queue carries the job this service publishes
// and the scan request the peer's API enqueues for the peer's worker when a user
// registers; the results queue carries the result this service consumes and the
// presence the peer publishes for each photograph a retroactive scan finds the
// user in, at the distance of that photograph's closest matching face.
//
// The names are a closed vocabulary, which is what makes the field a name rather
// than a value: a body is read as the type it declares, and one declaring a type
// the decoder reading it does not own is refused by name. The two that are not
// this service's own are named here all the same, because a vocabulary is not
// half a document — the peer's half speaks these four strings, and a reader of
// this one needs the whole set to know what "not a job" means.
const (
	MessageTypeJob         = "job"
	MessageTypeScanRequest = "scan_request"
	MessageTypeResult      = "result"
	MessageTypePresence    = "presence"
)

// The two refusal codes.
const (
	// codeInvalidMessage is the code on every refusal about the body itself.
	codeInvalidMessage = "invalid_message"
	// codeUnknownVersion is the code on a body declaring a contract this
	// service does not speak. It is counted apart from a malformed body because
	// a peer mid-deploy is a different problem from a peer that is broken.
	codeUnknownVersion = "unknown_schema_version"
)

// How much of a caller's text a refusal may repeat. A field name is short by
// nature, a version is bounded above, and the sentence is capped so that
// nothing a sender chooses can carry a body out to a log.
const (
	maxFieldName   = 32
	maxSentence    = 256
	maxVersionEcho = 64
)

// The only two message states. The peer's database has a third row state,
// `processing`, describing a job inside that service while it runs; it is never
// a message state and is refused here.
// The two message statuses. `processing` is a row state inside the peer and is
// never a message state, which is why a body carrying it is refused.
//
// Status is a plain string on the wire rather than an enum this package owns, so
// a consumer's switch over it has no third case to write.
const (
	StatusCompleted = "completed"
	StatusFailed    = "failed"
)

// urlScheme is the one thing a bare bucket name or object key cannot carry. A
// signed URL looks legitimate *inside* a legitimate field, so the unknown-field
// check passes it straight through; this is the separate guard that refuses it.
const urlScheme = "://"

// The bounds on the numeric fields the messages carry.
//
// They are checked here rather than at the write because a value that is wrong
// is wrong the moment it is read, and no column can correct it afterwards:
// faces_detected has no check constraint, and processed_at is the value every
// later delivery of the same job key is compared against.
//
// faces_detected has a floor and deliberately no ceiling. The producer's half of
// this contract bounds it not at all — `faces_detected: int` in
// services/face-recognition/schemas/messages.py, "how many faces the detection
// stage found" — and a refusal here is permanent: the delivery goes to the
// dead-letter queue, the photo never leaves `queued`, and the reconciler does not
// re-queue it. A count that is merely large is an odd number in a listing;
// refusing a count the producer considers valid loses the result for good.
const (
	// minPlausibleUnix is 2020-01-01T00:00:00Z, before which no message this
	// contract describes can have been produced. A value below it is the wrong
	// unit: milliseconds and nanoseconds both land far outside the range a Unix
	// timestamp in seconds occupies.
	minPlausibleUnix = 1577836800

	// maxClockSkew is how far ahead of this service's own clock a peer's
	// timestamp may be. A peer's clock is not this one's, so demanding "not
	// after now" would refuse honest messages — but past a day the value is not
	// a clock slightly out of step with this one; it is a moment no reader can
	// place, and nothing downstream can correct for another machine's clock.
	maxClockSkew = 24 * time.Hour
)

// jobKeyReason is why a malformed key is refused. It names the shape rather
// than repeating the key, which is caller text like any other value.
const jobKeyReason = "must be evt:<event_id>/photo:<photo_id>"

// matchFields is every member of a match. It carries a user id and a distance
// and nothing else: no name, no image, no vector.
var matchFields = []string{"user_id", "distance"}

// jobFields, resultFields and presenceFields are every member the contract gives
// each message. A member that is not one of these is refused rather than
// ignored: this is the guard against a producer that helpfully embeds the photo,
// the vector or a renamed score in the message.
var (
	jobFields = []string{
		"message_type", "schema_version", "job_key", "event_id", "photo_id",
		"bucket", "object_key", "enqueued_at",
	}
	resultFields = []string{
		"message_type", "schema_version", "job_key", "event_id", "photo_id",
		"status", "faces_detected", "matches", "error", "processed_at",
	}
	// A presence has no job_key and no status: it answers no job, and it is not
	// a report about a photo's processing but one match added to a photo that
	// was finished before the user it names existed.
	presenceFields = []string{
		"schema_version", "message_type", "event_id", "photo_id", "user_id",
		"distance", "matched_at",
	}
)

// versionShape is what a version looks like: `1.0`, `v3.1`, `1.2.0-rc1`,
// `1.0.0+build7`. Anchored and narrow on purpose — the echo exists so an
// operator can read the version a producer sent, so a value that is not one is
// a payload in the field's place and is named rather than quoted. A length cap
// alone would not do: a URL carries credentials in its first few characters.
var versionShape = regexp.MustCompile(`^v?\d+(?:\.\d+){0,3}(?:[-+][0-9A-Za-z.]{1,16})?$`)

// Error is a refusal: a machine-readable code, a retry polarity and the field
// that failed, when one did.
//
// Every refusal this package makes is Permanent — an unparseable body, a
// missing field, an unknown version and a location carrying a URL will none of
// them succeed on a retry, so a consumer can delete the message without asking
// which kind it caught. The transient half of that taxonomy belongs to the
// storage and inference layers and is not built here.
//
// The message is for a human and is never parsed; the code is the stable name a
// caller records. Neither carries the body.
type Error struct {
	Code      string
	Permanent bool
	Field     string

	// reason is the sentence after the field name, built here and bounded in
	// Error. It is unexported so that a refusal can only be built by this
	// package, which is what keeps caller text out of it.
	reason string
}

// Error renders the refusal as `code: field: reason`, with the sentence bounded
// so that no sender-chosen key can make it long.
func (e *Error) Error() string {
	sentence := e.reason
	if e.Field != "" {
		sentence = e.Field + ": " + sentence
	}
	return bounded(e.Code+": "+sentence, maxSentence)
}

// JobKey is the idempotency key both messages carry:
// `evt:<event_id>/photo:<photo_id>`.
//
// A job already recorded under a key is acknowledged without being processed
// again, so the two ids the message carries are the whole of it.
func JobKey(eventID, photoID uuid.UUID) string {
	return "evt:" + eventID.String() + "/photo:" + photoID.String()
}

// Job is one event photo to process, as this service enqueues it.
//
// The photo is named, not carried: Bucket and ObjectKey are where the peer
// fetches it from, two separate fields so that a bucket allow-list needs the
// message and nothing else. `distance`, bytes, crops and credentials never
// appear — a job carries an object location and nothing else.
//
// MessageType says which of the job queue's two messages this is, and it is
// always MessageTypeJob: the peer's API enqueues a scan request onto the same
// queue, so a body names its own type rather than leaving a consumer to read it
// as whatever that queue usually holds. It has no default here — a job built
// without one is refused by EncodeJob, which is what stops this service from
// publishing a body the peer will not read.
type Job struct {
	MessageType   string    `json:"message_type"`
	SchemaVersion string    `json:"schema_version"`
	JobKey        string    `json:"job_key"`
	EventID       uuid.UUID `json:"event_id"`
	PhotoID       uuid.UUID `json:"photo_id"`
	Bucket        string    `json:"bucket"`
	ObjectKey     string    `json:"object_key"`
	EnqueuedAt    int64     `json:"enqueued_at"`
}

// Match is one registered user a face in the photo resembles.
//
// Distance is the index's cosine comparison — lower is better, 0.0 is
// identical — and it is never named or derived into a `confidence`, which ranks
// in the opposite direction and would invert every match a consumer read. It is
// a finite number: NaN and the two infinities all serialise to `null`, which
// this package's own parser refuses, so a match carrying one could not be read
// back off the queue.
type Match struct {
	UserID   uuid.UUID `json:"user_id"`
	Distance float64   `json:"distance"`
}

// Result is what the peer publishes for one job it has finished.
//
// A result is published for every terminal outcome. A photo with no faces and a
// photo whose faces match nobody both produce Status "completed" with an empty
// Matches — that is how this service tells "processed, nothing found" apart
// from "still pending" — and only a permanent failure produces "failed".
//
// Error is null when the status is completed and carries the failure's code
// when it is failed. That pairing is the producer's obligation rather than a
// rule this package enforces, exactly as the peer does not enforce it.
//
// MessageType says which of the results queue's two messages this is, and it is
// always MessageTypeResult: a presence rides the same queue, and it is a type of
// its own rather than a second result because it answers no job — a result's
// JobKey is the one this service mints, and a presence has no job to key.
type Result struct {
	MessageType   string    `json:"message_type"`
	SchemaVersion string    `json:"schema_version"`
	JobKey        string    `json:"job_key"`
	EventID       uuid.UUID `json:"event_id"`
	PhotoID       uuid.UUID `json:"photo_id"`
	Status        string    `json:"status"`
	FacesDetected int64     `json:"faces_detected"`
	Matches       []Match   `json:"matches"`
	Error         *string   `json:"error"`
	ProcessedAt   int64     `json:"processed_at"`
}

// Presence is one photograph a retroactive scan found a newly registered user
// in, as the peer publishes it. One presence is published per photograph rather
// than per stored face: the scan collapses a photograph's faces to the one
// closest to the user, so the distance a presence carries is that face's.
//
// It is the answer to a scan request and not to a job: the user registered after
// the photo was processed, so there is no job for this message to answer and no
// job_key to key it by. What it names is the photo the scan found them in — the
// id itself, not a key a consumer has to look the photo up by — and one match
// for that user is what a consumer adds to it.
//
// It is a type of its own rather than a second result because a result's JobKey
// is the one this service mints and a presence has no job to key: read as a
// result it would be a result missing its key, reported as a broken body rather
// than as the finding it is. MessageType is always MessageTypePresence, so a
// consumer is told which of the results queue's two messages it holds.
//
// Distance is the same index comparison a Match carries, under the same name and
// held to the same rule — lower is better, 0.0 is identical, never renamed into
// a confidence — because it is the same comparison for the closest stored face
// the scan probed rather than one the forward pipeline matched.
type Presence struct {
	SchemaVersion string    `json:"schema_version"`
	MessageType   string    `json:"message_type"`
	EventID       uuid.UUID `json:"event_id"`
	PhotoID       uuid.UUID `json:"photo_id"`
	UserID        uuid.UUID `json:"user_id"`
	Distance      float64   `json:"distance"`
	MatchedAt     int64     `json:"matched_at"`
}

// Message is one body off the results queue, as whichever type it declared.
// Exactly one of the two pointers is set: DecodeMessage reads message_type
// before anything else and validates the body against that type alone.
type Message struct {
	Result   *Result
	Presence *Presence
}

// Kind is the type the body declared: MessageTypeResult or MessageTypePresence.
//
// The queue's log lines carry it, because "a presence arrived" and "a result
// arrived" are different things for an operator to be reading about, and a line
// that did not say which would leave the reader to infer it from whichever id
// happened to be printed beside it. A zero Message declared nothing, so it
// reports no kind rather than guessing one; no decoder returns one.
func (m Message) Kind() string {
	switch {
	case m.Presence != nil:
		return MessageTypePresence
	case m.Result != nil:
		return MessageTypeResult
	default:
		return ""
	}
}

// JobKey is the idempotency key of the job this message answers, and "" for a
// presence.
//
// A presence answers no job — nothing correlated with one, and it must not go
// through the ledger, which is keyed by exactly this string — so an empty key is
// the truthful answer rather than a missing value. It is also the safe one: a
// presence recorded under some other key would suppress the result that key
// belongs to, and a photo would be left in a state no message explains.
func (m Message) JobKey() string {
	if m.Result != nil {
		return m.Result.JobKey
	}
	return ""
}

// PhotoID is the photo this message is about: the one a result was produced for,
// or the one a presence found the user in.
//
// It is what every log line along the path to the photo correlates by, so it is
// answered for whichever type the message is — a presence names its photo
// directly and has no key to be printed in its place.
func (m Message) PhotoID() uuid.UUID {
	if m.Presence != nil {
		return m.Presence.PhotoID
	}
	if m.Result != nil {
		return m.Result.PhotoID
	}
	return uuid.Nil
}

// DecodeJob reads one queue body as a job message.
//
// Separate from DecodeResult rather than one decoder with a direction argument:
// the two directions have genuinely different rules — a job has the bare-value
// checks on its location, a result has status, matches and a finite distance —
// and a single decoder would have to ask which one it was before it could read
// anything. Each decoder answers that for itself instead: it reads the type the
// body declares, and a body that declares anything but a job is refused rather
// than read with the wrong rules. If the type is absent, the shared correlation
// fields are checked first so both decoders report the same malformed field.
func DecodeJob(body []byte) (Job, error) {
	obj, err := object(body)
	if err != nil {
		return Job{}, err
	}
	if err = checkVersion(obj); err != nil {
		return Job{}, err
	}
	_, hasMessageType := obj["message_type"]
	if hasMessageType {
		if err = checkMessageType(obj, MessageTypeJob); err != nil {
			return Job{}, err
		}
	}
	if err = only(obj, jobFields...); err != nil {
		return Job{}, err
	}

	var job Job
	job.MessageType = MessageTypeJob
	job.SchemaVersion = SchemaVersion
	if job.JobKey, job.EventID, job.PhotoID, err = correlate(obj); err != nil {
		return Job{}, err
	}
	if !hasMessageType {
		if err = checkMessageType(obj, MessageTypeJob); err != nil {
			return Job{}, err
		}
	}
	if job.Bucket, err = field[string](obj, "bucket"); err != nil {
		return Job{}, err
	}
	if err = checkBare("bucket", job.Bucket); err != nil {
		return Job{}, err
	}
	if job.ObjectKey, err = field[string](obj, "object_key"); err != nil {
		return Job{}, err
	}
	if err = checkBare("object_key", job.ObjectKey); err != nil {
		return Job{}, err
	}
	if job.EnqueuedAt, err = field[int64](obj, "enqueued_at"); err != nil {
		return Job{}, err
	}
	return job, nil
}

// DecodeResult reads one queue body as a result message.
//
// The type is read before the message fields: the results queue carries a
// second type, and a body that declares one this decoder does not own is
// refused by name rather than read as a result missing its job. If the type is
// absent, the shared correlation fields are checked first so both decoders
// report the same malformed field.
func DecodeResult(body []byte) (Result, error) {
	obj, err := object(body)
	if err != nil {
		return Result{}, err
	}
	if err = checkVersion(obj); err != nil {
		return Result{}, err
	}
	_, hasMessageType := obj["message_type"]
	if hasMessageType {
		if err = checkMessageType(obj, MessageTypeResult); err != nil {
			return Result{}, err
		}
	}
	if err = only(obj, resultFields...); err != nil {
		return Result{}, err
	}

	var result Result
	result.MessageType = MessageTypeResult
	result.SchemaVersion = SchemaVersion
	if result.JobKey, result.EventID, result.PhotoID, err = correlate(obj); err != nil {
		return Result{}, err
	}
	if !hasMessageType {
		if err = checkMessageType(obj, MessageTypeResult); err != nil {
			return Result{}, err
		}
	}
	if result.Status, err = field[string](obj, "status"); err != nil {
		return Result{}, err
	}
	if result.Status != StatusCompleted && result.Status != StatusFailed {
		return Result{}, refuse("status", `must be "completed" or "failed" and nothing else`)
	}
	if result.FacesDetected, err = field[int64](obj, "faces_detected"); err != nil {
		return Result{}, err
	}
	if result.FacesDetected < 0 {
		// A count cannot be negative. It is the one value here that is impossible
		// rather than merely implausible, which is what makes refusing it safe.
		return Result{}, refuse("faces_detected", "must be a count of faces, and a count cannot be negative")
	}
	if result.Matches, err = matches(obj); err != nil {
		return Result{}, err
	}
	if result.Error, err = failureCode(obj); err != nil {
		return Result{}, err
	}
	if result.ProcessedAt, err = field[int64](obj, "processed_at"); err != nil {
		return Result{}, err
	}
	if err = checkProcessedAt(result.ProcessedAt); err != nil {
		return Result{}, err
	}
	return result, nil
}

// DecodePresence reads one queue body as a presence message.
//
// The version and the declared type are read first, exactly as they are in the
// other two: a body that declares anything but a presence is refused by name
// rather than read as a presence missing the fields a result has.
//
// job_key is not read and not checked. The key exists so a consumer can resolve
// the photo behind a message by looking it up, and a presence already carries
// the photo's id — a key on it would be a second, redundant spelling of the same
// photo, and one that a caller could compare where it should be comparing ids.
func DecodePresence(body []byte) (Presence, error) {
	obj, err := object(body)
	if err != nil {
		return Presence{}, err
	}
	if err = checkVersion(obj); err != nil {
		return Presence{}, err
	}
	if err = checkMessageType(obj, MessageTypePresence); err != nil {
		return Presence{}, err
	}
	if err = only(obj, presenceFields...); err != nil {
		return Presence{}, err
	}

	var presence Presence
	presence.MessageType = MessageTypePresence
	presence.SchemaVersion = SchemaVersion
	if presence.EventID, err = id(obj, "event_id"); err != nil {
		return Presence{}, err
	}
	if presence.PhotoID, err = id(obj, "photo_id"); err != nil {
		return Presence{}, err
	}
	if presence.UserID, err = id(obj, "user_id"); err != nil {
		return Presence{}, err
	}
	if presence.Distance, err = finiteNumber(obj, "distance"); err != nil {
		return Presence{}, err
	}
	if presence.MatchedAt, err = field[int64](obj, "matched_at"); err != nil {
		return Presence{}, err
	}
	if err = checkMatchedAt(presence.MatchedAt); err != nil {
		return Presence{}, err
	}
	return presence, nil
}

// DecodeMessage reads one body off the results queue as the type it declares.
//
// This is the decoder a consumer holds a body up to when it does not already
// know which of the queue's two messages it is reading, and the body's own
// message_type is what picks between them. It is read after the version and
// before anything else, and the whole body then goes to the decoder that owns
// that type — never to both, never to the caller to decide, and never read with
// one decoder's rules when it declared the other's.
//
// A body declaring a type this queue does not carry is refused by name, exactly
// as one declaring the other direction's type is refused by a single-type
// decoder. The pair here is the queue's rather than the service's: the other two
// names in the vocabulary belong to the job queue and are not read here.
//
// The arm reads the version and the type again for itself, and that is
// deliberate: those two rules have to hold for a message read directly as well
// as through this dispatcher, and one place stating them is what keeps the two
// paths from drifting into different answers for the same body.
func DecodeMessage(body []byte) (Message, error) {
	obj, err := object(body)
	if err != nil {
		return Message{}, err
	}
	if err = checkVersion(obj); err != nil {
		return Message{}, err
	}

	declared, err := field[string](obj, "message_type")
	if err != nil {
		return Message{}, err
	}
	switch declared {
	case MessageTypeResult:
		result, err := DecodeResult(body)
		if err != nil {
			return Message{}, err
		}
		return Message{Result: &result}, nil
	case MessageTypePresence:
		presence, err := DecodePresence(body)
		if err != nil {
			return Message{}, err
		}
		return Message{Presence: &presence}, nil
	default:
		// The value is named and never shown. Four names are the whole
		// vocabulary, so what sits in the field when it is not one of them is as
		// likely to be a URL as a type.
		return Message{}, refuse("message_type", `must be "`+MessageTypeResult+`" or "`+MessageTypePresence+`" and nothing else`)
	}
}

// checkPlausibleUnix refuses a timestamp no message of this contract could
// honestly carry: before 2020, or far enough ahead of this service's own clock
// that no peer of it could have recorded the moment yet.
//
// Two ways of getting a Unix timestamp wrong land in the same place here: the
// wrong unit, since milliseconds and nanoseconds both sit outside the range a
// timestamp in seconds occupies, and a clock far enough out of step with this one
// that the moment has not happened yet.
func checkPlausibleUnix(name string, at int64) *Error {
	if at < minPlausibleUnix || at > time.Now().Add(maxClockSkew).Unix() {
		return refuse(name, "must be a Unix timestamp in seconds, not before 2020 and not in the future")
	}
	return nil
}

// checkProcessedAt holds a result's processed_at to that bound.
//
// The reason is not tidiness: the ledger keeps the newest processed_at it has
// seen for a job key and admits only something newer, so a timestamp far in the
// future is not a wrong number in a field — it is a claim that can never be
// superseded. Every later result for that job key would be dropped as stale,
// without an error and without a log, and the photo would never leave the state
// it is in.
func checkProcessedAt(processedAt int64) *Error {
	return checkPlausibleUnix("processed_at", processedAt)
}

// checkMatchedAt holds a presence's matched_at to the same bound.
//
// Nothing compares a presence's timestamp against anything — the match is
// upserted once and the row it writes is the whole of what it does — so the
// stakes are smaller than processed_at's. The bound is here because the two ways
// of getting a Unix timestamp wrong are the same two ways, and this decoder is
// the only place the value is ever read: a moment in the wrong unit, or one no
// clock has reached, is refused rather than recorded as when the match was made.
func checkMatchedAt(matchedAt int64) *Error {
	return checkPlausibleUnix("matched_at", matchedAt)
}

// EncodeJob serialises a job for the queue, and reads its own output back
// through DecodeJob first: this service cannot publish a message it would
// refuse to consume. A job whose bucket carries a signed URL is refused here
// rather than on the far side of the queue, where the failure would be
// somebody else's to diagnose.
func EncodeJob(j Job) ([]byte, error) {
	body, err := json.Marshal(j)
	if err != nil {
		return nil, refuse("", "the job could not be encoded")
	}
	if _, err := DecodeJob(body); err != nil {
		return nil, err
	}
	return body, nil
}

// ── the body ──────────────────────────────────────────────────────────────────

// object decodes body as exactly one JSON object. A batch array, a scalar, a
// JSON null, an empty or truncated body, and a second document after the first
// are all refused here: one body is one message, and there is no other shape to
// guess at.
func object(body []byte) (map[string]json.RawMessage, *Error) {
	dec := json.NewDecoder(bytes.NewReader(body))

	var obj map[string]json.RawMessage
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, refuse("", "the message body is not a JSON object")
	}
	// A body that keeps going after its first object is two messages, not one.
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return nil, refuse("", "the message body is not one JSON object")
	}
	return obj, nil
}

// element decodes one nested object — an element of `matches` — holding it to
// the same rule the body is held to. A decoder's unknown-field check stops at
// the object it was pointed at, so this is where a match gets its own.
func element(raw json.RawMessage, path string) (map[string]json.RawMessage, *Error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, refuse(path, "is not a JSON object")
	}
	return obj, nil
}

// only refuses any member the message has no field for. It is called on every
// object this package decodes, so the rule holds at each level rather than only
// at the outermost one.
//
// It compares keys exactly, rather than leaning on a decoder's unknown-field
// check: encoding/json matches a key to a field case-insensitively, so such a
// decoder would read `EVENT_ID` as `event_id` and let the renamed key through.
func only(obj map[string]json.RawMessage, allowed ...string) *Error {
	var extra []string
	for name := range obj {
		if !slices.Contains(allowed, name) {
			extra = append(extra, name)
		}
	}
	if len(extra) == 0 {
		return nil
	}
	// Map order is random, so a body with two unknown keys would otherwise name
	// a different one on each run.
	sort.Strings(extra)
	return refuse(extra[0], "is not a field of this message")
}

// checkMessageType reads message_type and holds it to the one type the decoder
// calling it owns.
//
// It is read at the same point the version is — before the unknown-field check
// and before any field of the message — because a body is read as the type it
// declares, not as whichever decoder saw it first. Two messages share each
// queue, and the other one's fields are not this one's: a result handed to the
// job decoder would otherwise come back as a job missing half a job and
// carrying five fields it has no place for, which is a report about a message
// nobody sent. The one thing wrong with it is the type it declared, and that is
// what a caller is told.
//
// The declared value is never repeated, though the vocabulary it is held to is
// four fixed names. This is a position a sender fills, and what sits in it is as
// likely to be a URL as a type — four names are what a legitimate producer puts
// there, not what every body does.
func checkMessageType(obj map[string]json.RawMessage, own string) *Error {
	declared, err := field[string](obj, "message_type")
	if err != nil {
		return err
	}
	if declared != own {
		return refuse("message_type", `must be "`+own+`" and nothing else`)
	}
	return nil
}

// checkVersion reads schema_version before anything else in the body, so a
// message from a contract this deployment does not implement is reported as
// exactly that. A body with no schema_version takes the same path: without it
// there is no contract to read the body against.
func checkVersion(obj map[string]json.RawMessage) *Error {
	raw, ok := obj["schema_version"]
	if !ok || isNull(raw) {
		return unknownVersion("none")
	}

	var declared string
	if err := json.Unmarshal(raw, &declared); err != nil {
		// A version of the wrong shape — an object carrying image bytes, a
		// number, a list — is named by its type and never shown.
		return unknownVersion(jsonTypeName(raw))
	}
	if declared == SchemaVersion {
		return nil
	}
	return unknownVersion(versionEcho(declared))
}

// unknownVersion is the one refusal that is not about a broken body: the body
// is a message from a contract this service does not implement. It is still
// permanent — redelivering it cannot teach this deployment a version it does
// not have.
func unknownVersion(shown string) *Error {
	return &Error{
		Code:      codeUnknownVersion,
		Permanent: true,
		Field:     "schema_version",
		reason: "unsupported schema_version " + shown + ": " +
			"this service speaks " + strconv.Quote(SchemaVersion),
	}
}

// versionEcho quotes the declared version when it is one and names it
// otherwise.
//
// A wrong version is what an operator needs to read during a rolling deploy, so
// a version is echoed whole — cut only so that an absurd one cannot make the
// failure long. Everything else is named and not shown: a field's name says
// nothing about what a sender put in it, and a URL can carry credentials before
// any cap would bite.
func versionEcho(version string) string {
	if !versionShape.MatchString(version) {
		return "a string that is not a version"
	}
	return strconv.Quote(bounded(version, maxVersionEcho))
}

// jsonTypeName names a JSON value's type without showing the value.
//
// A value that is not a version is a payload in the field's place, and a URL
// carries credentials in its first characters — so the type is reported and the
// value never is.
func jsonTypeName(raw json.RawMessage) string {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return "an unreadable value"
	}

	switch value.(type) {
	case map[string]any:
		return "a JSON dict"
	case []any:
		return "a JSON list"
	case string:
		return "a JSON string"
	case bool:
		return "a JSON bool"
	case nil:
		return "none"
	case float64:
		return "a JSON number"
	default:
		return "a JSON value"
	}
}

// ── the fields ────────────────────────────────────────────────────────────────

// field decodes obj[name], refusing an absent member, a null one, and one whose
// JSON type is not the type the contract gives the field.
//
// Every field of every message is required, so there is no default to fall back
// on: a nullable field is still a present one, and `""`/`0`/`null` is never
// read as "absent".
func field[T any](obj map[string]json.RawMessage, name string) (T, *Error) {
	var value T

	raw, ok := obj[name]
	if !ok {
		return value, refuse(name, "is required")
	}
	if isNull(raw) {
		return value, refuse(name, "must not be null")
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return value, refuse(name, "is not the type this field requires")
	}
	return value, nil
}

// id decodes a field the contract says is a UUID.
func id(obj map[string]json.RawMessage, name string) (uuid.UUID, *Error) {
	text, err := field[string](obj, name)
	if err != nil {
		return uuid.Nil, err
	}
	parsed, parseErr := uuid.Parse(text)
	if parseErr != nil {
		return uuid.Nil, refuse(name, "must be a UUID")
	}
	return parsed, nil
}

// checkJobKey holds job_key to the key this message's own two ids build.
//
// contracts.md records that spelling as a producer convention and does not
// enforce it, and the peer accepts any string; this side is stricter on
// purpose, because every job_key in the system is one JobKey built and a
// consumer resolves the photo behind a result by looking that key up. Anything
// else — another spelling of the same UUID, a key naming a different photo than
// the message does — would be recorded under one string and looked up under
// another, and the result would land with no photo to apply it to.
func checkJobKey(key string, eventID, photoID uuid.UUID) *Error {
	if key != JobKey(eventID, photoID) {
		return refuse("job_key", jobKeyReason)
	}
	return nil
}

// correlate reads the correlation triple both messages carry — job_key and the
// two ids it is built from — and holds the key to the ids beside it.
//
// One function rather than the same three lines in each decoder, because this
// is one rule rather than one rule per direction: the key the system looks a
// photo up by is the key this service mints, whatever queue the message
// arrived on. A copy per decoder errs in one direction only — a rule added to
// one of them accepts, off the other queue, the body it was written to refuse.
func correlate(obj map[string]json.RawMessage) (string, uuid.UUID, uuid.UUID, *Error) {
	key, err := field[string](obj, "job_key")
	if err != nil {
		return "", uuid.Nil, uuid.Nil, err
	}
	eventID, err := id(obj, "event_id")
	if err != nil {
		return "", uuid.Nil, uuid.Nil, err
	}
	photoID, err := id(obj, "photo_id")
	if err != nil {
		return "", uuid.Nil, uuid.Nil, err
	}
	if err = checkJobKey(key, eventID, photoID); err != nil {
		return "", uuid.Nil, uuid.Nil, err
	}
	return key, eventID, photoID, nil
}

// checkBare refuses a location that carries a URL scheme. A message holding one
// would put credentials on the queue and aim the fetch at wherever the URL
// points, so the allow-list downstream is not the only thing standing in its
// way.
func checkBare(name, value string) *Error {
	// Present but empty is still no location. The field is required, and a job
	// naming no bucket would be fetched from nowhere — the peer cannot read a
	// message that says "somewhere".
	if value == "" {
		return refuse(name, "must not be empty")
	}
	if strings.Contains(value, urlScheme) {
		return refuse(name, "must be a bare value, not a URL with a scheme")
	}
	return nil
}

// matches reads the ranking: required, possibly empty, and every element held
// to its own two fields. An unknown member inside one is refused exactly as it
// is at the top level, which is what stops a producer from embedding a vector
// or a renamed score where a match should be.
func matches(obj map[string]json.RawMessage) ([]Match, *Error) {
	raw, ok := obj["matches"]
	if !ok {
		return nil, refuse("matches", "is required")
	}
	if isNull(raw) {
		return nil, refuse("matches", "must be a list, not null")
	}

	var elements []json.RawMessage
	if err := json.Unmarshal(raw, &elements); err != nil {
		return nil, refuse("matches", "must be a list")
	}

	// An empty list decodes to an empty list, never to nil: `matches` is
	// required and may be empty, and a consumer must be able to tell that from
	// a field that was never there.
	out := make([]Match, 0, len(elements))
	for index, rawMatch := range elements {
		match, err := match(rawMatch, index)
		if err != nil {
			return nil, err
		}
		out = append(out, match)
	}
	return out, nil
}

// match reads one element of matches at the same strictness as the body it sits
// in, reporting its failures by their path inside that body.
func match(raw json.RawMessage, index int) (Match, *Error) {
	path := fmt.Sprintf("matches.%d", index)

	obj, err := element(raw, path)
	if err != nil {
		return Match{}, err
	}
	if err := only(obj, matchFields...); err != nil {
		return Match{}, at(path, err)
	}

	userID, err := id(obj, "user_id")
	if err != nil {
		return Match{}, at(path, err)
	}

	// A match's distance is read by the same rule a presence's is: one
	// comparison from one index, so the two fields fail alike and report the
	// same failure. The refusal is re-pointed at matches.N.distance, where a
	// reader finds it.
	distance, err := finiteNumber(obj, "distance")
	if err != nil {
		return Match{}, at(path, err)
	}

	return Match{UserID: userID, Distance: distance}, nil
}

// finiteNumber reads a distance: a JSON number, and a finite one.
//
// It is read here rather than through field[T] because every way of being a
// number that cannot be used is the same failure with the same reason — null,
// which is what NaN and both infinities serialise to, an oversized literal that
// overflows the float64, a bool, and a string that reads like a number. JSON
// cannot spell NaN or either infinity at all, so a body hand-written to carry
// one is not JSON and is refused before any field is read.
//
// The value is the score a consumer ranks a face by, so a distance it could not
// read back off the queue is refused here — by the time the body arrives the
// peer has already recorded its job as finished, and nothing asks it again.
func finiteNumber(obj map[string]json.RawMessage, name string) (float64, *Error) {
	raw, ok := obj[name]
	if !ok {
		return 0, refuse(name, "is required")
	}

	var value float64
	if isNull(raw) || json.Unmarshal(raw, &value) != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, refuse(name, "must be a finite number")
	}
	return value, nil
}

// failureCode reads `error`, the one nullable field: null is a value here and
// still has to be present, so an absent member is refused and a null one
// becomes a nil pointer rather than an empty string.
func failureCode(obj map[string]json.RawMessage) (*string, *Error) {
	raw, ok := obj["error"]
	if !ok {
		return nil, refuse("error", "is required")
	}
	if isNull(raw) {
		return nil, nil
	}

	var code string
	if err := json.Unmarshal(raw, &code); err != nil {
		return nil, refuse("error", "must be a string or null")
	}
	return &code, nil
}

// isNull reports whether raw is the JSON literal null, which decoding into a
// value would silently leave at its zero value rather than refuse.
func isNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// at re-points a refusal at the path the field it names sits at: the same
// failure one level down is reported as matches.0.user_id, where a reader finds
// it.
func at(prefix string, err *Error) *Error {
	err.Field = prefix + "." + err.Field
	return err
}

// ── refusals ──────────────────────────────────────────────────────────────────

// refuse builds a refusal. Every one this package makes is permanent: none of
// the shapes above becomes usable by being delivered again.
func refuse(field, reason string) *Error {
	return &Error{
		Code:      codeInvalidMessage,
		Permanent: true,
		Field:     bounded(field, maxFieldName),
		reason:    reason,
	}
}

// bounded cuts value at limit characters and marks that it was cut, so that a
// long key reads as a name rather than as a body. It counts characters rather
// than bytes, because a key is arbitrary text and cutting one mid-rune would
// put invalid UTF-8 in a log.
func bounded(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit]) + "..."
}
