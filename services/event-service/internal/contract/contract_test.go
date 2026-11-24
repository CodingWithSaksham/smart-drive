package contract

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// The fixtures under tests/testdata/contract are vendored verbatim from
// services/face-recognition/schemas/fixtures/, where the peer's own suite
// (tests/unit/test_contracts.py) reads them and where services/face-recognition/
// docs/contracts.md quotes them. The contract is one document with two
// implementations, so the two suites are held to the same bytes; re-copy them
// with
//
//	cp ../face-recognition/schemas/fixtures/*.json \
//	    tests/testdata/contract/
//
// from this service's directory, and the guard at the bottom of this file fails
// if a fixture arrives that no case here reads.
const fixtureDir = "../../tests/testdata/contract"

// fixtureCase is one fixture, the direction it is read in, and the refusal it
// must draw.
type fixtureCase struct {
	file   string             // the fixture, relative to fixtureDir
	decode func([]byte) error // the decoder that direction goes through
	// want is the refusal's code, never merely that something failed: a fixture
	// that starts failing for another reason must not pass this table. "" means
	// the contract accepts the body.
	want string
	// field is the field the refusal must name, so a broad "it was refused" can
	// never stand in for the rule the fixture demonstrates.
	field string
	// part is a phrase the refusal must carry, for the cases where the code and
	// the field do not say which rule was broken — `bucket` is named both by a
	// missing bucket and by a URL in one.
	part string
}

// fixtureCases is every fixture in the directory: the six the contract accepts
// and the fifteen it refuses. One case per file, named for what it shows, with
// the reason docs/contracts.md gives for it.
var fixtureCases = []fixtureCase{
	// The happy paths.
	{"job_valid.json", decodeJob, "", "", ""},
	{"result_valid.json", decodeResult, "", "", ""},
	{"result_valid_no_matches.json", decodeResult, "", "", ""},
	{"result_valid_nobody_matched.json", decodeResult, "", "", ""},
	// A scan request is the job queue's other type, and one this service never
	// receives: the peer's API enqueues it for the peer's worker. It is read
	// here all the same — the contract is one document with two implementations,
	// and a fixture no case reads is a claim nothing checks.
	{"scan_request_valid.json", decodeScanRequest, "", "", ""},
	// A presence is the results queue's other type, and the one this service is
	// learning to consume: the peer publishes one for each stored event face a
	// retroactive scan finds a newly registered user in. It is read here through
	// the decoder that owns it, which is what makes this the pair of the two
	// types the results queue carries.
	{"presence_valid.json", decodePresence, "", "", ""},

	// A required field is missing. Every field is required, so a consumer reads
	// one without first asking whether the producer sent it.
	{"job_missing_event_id.json", decodeJob, "invalid_message", "event_id", "is required"},
	{"job_missing_photo_id.json", decodeJob, "invalid_message", "photo_id", "is required"},
	{"job_missing_job_key.json", decodeJob, "invalid_message", "job_key", "is required"},
	{"job_missing_bucket.json", decodeJob, "invalid_message", "bucket", "is required"},
	{"job_missing_object_key.json", decodeJob, "invalid_message", "object_key", "is required"},

	// A version this deployment does not speak. It is reported as exactly that
	// rather than as a list of fields the body was never going to have, and it
	// is permanent: redelivering it cannot teach this service a version.
	{"job_unknown_version.json", decodeJob, "unknown_schema_version", "schema_version", "2.0"},
	{"job_version_is_an_object.json", decodeJob, "unknown_schema_version", "schema_version", "a JSON dict"},
	{"job_signed_url_in_schema_version.json", decodeJob, "unknown_schema_version", "schema_version", "a string that is not a version"},

	// The type, read at the same point and for the same reason: two messages
	// share each queue, and a body is answered as the type it declares. The
	// second fixture carries a presigned URL under the key — four names are the
	// whole vocabulary, so a value outside it is a payload in the field's place,
	// and the field is named while the value is not.
	{"job_missing_message_type.json", decodeJob, "invalid_message", "message_type", "is required"},
	{"job_unknown_message_type.json", decodeJob, "invalid_message", "message_type", `must be "job"`},

	// A URL inside a field that must hold a bare value. The unknown-field check
	// cannot catch this one — the field is a real field — so it is a check of
	// its own.
	{"job_signed_url_in_bucket.json", decodeJob, "invalid_message", "bucket", "must be a bare value"},
	{"job_signed_url_in_object_key.json", decodeJob, "invalid_message", "object_key", "must be a bare value"},

	// A member the message has no field for: the photo itself, base64.
	{"job_base64_image.json", decodeJob, "invalid_message", "image_base64", "is not a field of this message"},

	// Valid JSON, but not an object: this contract is one message, not a batch.
	{"job_not_an_object.json", decodeJob, "invalid_message", "", "not a JSON object"},

	// `processing` is a row state inside the peer, describing a job while it
	// runs. It is never a message state.
	{"result_processing_status.json", decodeResult, "invalid_message", "status", `must be "completed" or "failed"`},
}

// bodyCase is a case with no fixture behind it: a body the fixture directory
// cannot hold, either because it is not JSON at all or because it was built by
// changing a message that is.
type bodyCase struct {
	name   string
	body   []byte
	decode func([]byte) error
	want   string
	field  string
}

// mustRefusal asserts that err is a refusal from this package and hands it back,
// so that every case in this file asserts the same four things: it is an
// *Error, it is permanent, and it
// carries a code.
func mustRefusal(t *testing.T, err error) *Error {
	t.Helper()

	var refusal *Error
	if !errors.As(err, &refusal) {
		t.Fatalf("error %v is not a *Error", err)
	}
	if !refusal.Permanent {
		t.Errorf("%v is not permanent; every refusal this package makes is", refusal)
	}
	return refusal
}

// readFixture is the fixture as the bytes a queue body would hold.
func readFixture(t *testing.T, name string) []byte {
	t.Helper()

	body, err := os.ReadFile(filepath.Join(fixtureDir, name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return body
}

// decodeJob, decodeResult, decodePresence and decodeMessage adapt the decoders
// to the shape the tables want: accepted or refused, with the message itself
// dropped.
func decodeJob(body []byte) error {
	_, err := DecodeJob(body)
	return err
}

func decodeResult(body []byte) error {
	_, err := DecodeResult(body)
	return err
}

func decodePresence(body []byte) error {
	_, err := DecodePresence(body)
	return err
}

// decodeMessage is the results queue's dispatcher: the decoder a consumer
// actually holds a body up to, so the table covers it wherever it covers the
// arms it chooses between.
func decodeMessage(body []byte) error {
	_, err := DecodeMessage(body)
	return err
}

// decodeScanRequest reads the job queue's other type as far as this service can
// read it: the version and the type the body declares, which are the two members
// every message of this contract carries and the two read before any model is
// chosen.
//
// This service neither publishes nor consumes a scan request — it is the peer's
// API and the peer's worker that exchange one — so there is no message of its
// own to decode the body into, and the fixture is read regardless. That is the
// point of the vendoring rule: the contract is one document with two
// implementations, and a fixture no case reads is a claim nothing checks.
func decodeScanRequest(body []byte) error {
	obj, err := object(body)
	if err != nil {
		return err
	}
	if err := checkVersion(obj); err != nil {
		return err
	}
	if err := checkMessageType(obj, MessageTypeScanRequest); err != nil {
		return err
	}
	return nil
}

// mutate builds a body the fixture directory has no file for, by decoding a
// valid fixture, changing it and encoding it again. The fixture it starts from
// is known to be valid, so a case that fails is failing for its own change.
func mutate(t *testing.T, fixture string, change func(map[string]any)) []byte {
	t.Helper()

	var body map[string]any
	if err := json.Unmarshal(readFixture(t, fixture), &body); err != nil {
		t.Fatalf("decode fixture %s: %v", fixture, err)
	}
	change(body)
	out, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("encode the changed %s: %v", fixture, err)
	}
	return out
}

// withLiteral replaces the first occurrence of from in a fixture with to. It is
// how a case spells a value JSON cannot encode from a Go value — a NaN or an
// Infinity literal, which have no Go spelling in encoding/json.
func withLiteral(t *testing.T, fixture, from, to string) []byte {
	t.Helper()

	text := string(readFixture(t, fixture))
	if !strings.Contains(text, from) {
		t.Fatalf("fixture %s does not contain %q", fixture, from)
	}
	return []byte(strings.Replace(text, from, to, 1))
}

// firstMatch is the first element of a decoded result's matches, for a case
// that changes one member of one match.
func firstMatch(t *testing.T, body map[string]any) map[string]any {
	t.Helper()

	matches, ok := body["matches"].([]any)
	if !ok || len(matches) == 0 {
		t.Fatal("the body carries no matches to change")
	}
	match, ok := matches[0].(map[string]any)
	if !ok {
		t.Fatal("the first match is not an object")
	}
	return match
}

// ── the fixtures ──────────────────────────────────────────────────────────────

func TestFixturesAreAcceptedOrRefusedForTheirOwnReason(t *testing.T) {
	for _, tt := range fixtureCases {
		t.Run(tt.file, func(t *testing.T) {
			err := tt.decode(readFixture(t, tt.file))

			if tt.want == "" {
				if err != nil {
					t.Fatalf("%s was refused: %v", tt.file, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("%s was accepted, want %s", tt.file, tt.want)
			}

			refusal := mustRefusal(t, err)
			if refusal.Code != tt.want {
				t.Errorf("code = %q, want %q (%v)", refusal.Code, tt.want, refusal)
			}
			if refusal.Field != tt.field {
				t.Errorf("field = %q, want %q (%v)", refusal.Field, tt.field, refusal)
			}
			if !strings.Contains(refusal.Error(), tt.part) {
				t.Errorf("%v does not mention %q", refusal, tt.part)
			}
		})
	}
}

func TestTheAcceptedFixturesDecodeFieldByField(t *testing.T) {
	// The ids both messages carry, as the fixtures spell them.
	eventID := uuid.MustParse("5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f")
	photoID := uuid.MustParse("b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d")

	t.Run("job_valid.json", func(t *testing.T) {
		job, err := DecodeJob(readFixture(t, "job_valid.json"))
		if err != nil {
			t.Fatalf("DecodeJob: %v", err)
		}

		if job.SchemaVersion != SchemaVersion {
			t.Errorf("SchemaVersion = %q, want %q", job.SchemaVersion, SchemaVersion)
		}
		// The type the body declares, read after the version and before anything
		// else in it. The queue this service publishes to carries a second type,
		// so the message says which it is rather than leaving the consumer to
		// guess.
		if job.MessageType != MessageTypeJob {
			t.Errorf("MessageType = %q, want %q", job.MessageType, MessageTypeJob)
		}
		if job.EventID != eventID || job.PhotoID != photoID {
			t.Errorf("ids = %s/%s, want %s/%s", job.EventID, job.PhotoID, eventID, photoID)
		}
		// The key the fixture carries is the one this service mints from the
		// two ids, which is what checkJobKey holds the wire to.
		if want := JobKey(eventID, photoID); job.JobKey != want {
			t.Errorf("JobKey = %q, want %q", job.JobKey, want)
		}
		// The location is two bare fields, never one URL.
		if job.Bucket != "smartdrive-event-photos" {
			t.Errorf("Bucket = %q", job.Bucket)
		}
		wantKey := "events/" + eventID.String() + "/" + photoID.String() + ".jpg"
		if job.ObjectKey != wantKey {
			t.Errorf("ObjectKey = %q, want %q", job.ObjectKey, wantKey)
		}
		if job.EnqueuedAt != 1730000000 {
			t.Errorf("EnqueuedAt = %d, want 1730000000", job.EnqueuedAt)
		}
	})

	t.Run("result_valid.json", func(t *testing.T) {
		result, err := DecodeResult(readFixture(t, "result_valid.json"))
		if err != nil {
			t.Fatalf("DecodeResult: %v", err)
		}

		if result.MessageType != MessageTypeResult {
			t.Errorf("MessageType = %q, want %q", result.MessageType, MessageTypeResult)
		}
		if result.Status != StatusCompleted {
			t.Errorf("Status = %q, want %q", result.Status, StatusCompleted)
		}
		if result.FacesDetected != 2 {
			t.Errorf("FacesDetected = %d, want 2", result.FacesDetected)
		}
		if result.ProcessedAt != 1730000004 {
			t.Errorf("ProcessedAt = %d, want 1730000004", result.ProcessedAt)
		}
		// error is null here and is still present: a completed result carries a
		// nil code rather than no field.
		if result.Error != nil {
			t.Errorf("Error = %q, want nil", *result.Error)
		}

		want := []Match{
			{UserID: uuid.MustParse("3d1c9f7a-4b2e-4c8d-9f1a-6e5b2c7d8a90"), Distance: 0.18},
			{UserID: uuid.MustParse("9f2b7e5c-1a3d-4b6f-8c9e-2d4a6b8c0e1f"), Distance: 0.42},
		}
		if !reflect.DeepEqual(result.Matches, want) {
			t.Errorf("Matches = %+v, want %+v", result.Matches, want)
		}
		// Ascending: the best match is first, which is what lower-is-better
		// means, and distance is the only score a match carries.
		if result.Matches[0].Distance >= result.Matches[1].Distance {
			t.Error("matches are not ranked by ascending distance")
		}
	})

	t.Run("presence_valid.json", func(t *testing.T) {
		presence, err := DecodePresence(readFixture(t, "presence_valid.json"))
		if err != nil {
			t.Fatalf("DecodePresence: %v", err)
		}

		if presence.MessageType != MessageTypePresence {
			t.Errorf("MessageType = %q, want %q", presence.MessageType, MessageTypePresence)
		}
		if presence.SchemaVersion != SchemaVersion {
			t.Errorf("SchemaVersion = %q, want %q", presence.SchemaVersion, SchemaVersion)
		}
		// The two ids are the stored face's: the event and the photo it was
		// indexed under. There is no third id and no key — the photo is named
		// directly, which is the lookup a consumer makes.
		if presence.EventID != eventID || presence.PhotoID != photoID {
			t.Errorf("ids = %s/%s, want %s/%s", presence.EventID, presence.PhotoID, eventID, photoID)
		}
		userID := uuid.MustParse("0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d")
		if presence.UserID != userID {
			t.Errorf("UserID = %s, want %s", presence.UserID, userID)
		}
		// The same comparison a match carries, under the same name and with the
		// same meaning: lower is better, and it is never renamed into a
		// confidence.
		if presence.Distance != 0.24 {
			t.Errorf("Distance = %v, want 0.24", presence.Distance)
		}
		if presence.MatchedAt != 1730000020 {
			t.Errorf("MatchedAt = %d, want 1730000020", presence.MatchedAt)
		}

		// The fixture carries exactly the seven members the contract gives a
		// presence, so presenceFields and the peer's file are held to each other
		// rather than to this decoder's idea of them.
		var members map[string]json.RawMessage
		if err := json.Unmarshal(readFixture(t, "presence_valid.json"), &members); err != nil {
			t.Fatalf("decode the fixture: %v", err)
		}
		carried := make([]string, 0, len(members))
		for name := range members {
			carried = append(carried, name)
		}
		sort.Strings(carried)
		want := append([]string(nil), presenceFields...)
		sort.Strings(want)
		if !reflect.DeepEqual(carried, want) {
			t.Errorf("fixture members = %v, want %v", carried, want)
		}
	})

	// Both of these are completed results with an empty matches list: a photo
	// with no faces and a photo whose faces matched nobody. This service tells
	// them apart from "still pending" by the result existing at all.
	for _, tt := range []struct {
		file          string
		facesDetected int64
	}{
		{"result_valid_no_matches.json", 0},
		{"result_valid_nobody_matched.json", 2},
	} {
		t.Run(tt.file, func(t *testing.T) {
			result, err := DecodeResult(readFixture(t, tt.file))
			if err != nil {
				t.Fatalf("DecodeResult: %v", err)
			}

			if result.Status != StatusCompleted {
				t.Errorf("Status = %q, want %q", result.Status, StatusCompleted)
			}
			if result.FacesDetected != tt.facesDetected {
				t.Errorf("FacesDetected = %d, want %d", result.FacesDetected, tt.facesDetected)
			}
			if len(result.Matches) != 0 {
				t.Errorf("Matches = %+v, want none", result.Matches)
			}
			// An empty list is a list: it must never come back nil, because a
			// consumer that re-encodes it would then read as a field that was
			// never there.
			if result.Matches == nil {
				t.Error("Matches decoded as nil; an empty list is [] on the wire")
			}
		})
	}
}

// ── the two types the results queue carries ───────────────────────────────────

// TestDecodeMessageAnswersABodyAsTheTypeItDeclares covers the results queue's
// dispatcher.
//
// The queue carries two types and a consumer holds a body up to it without
// knowing which one arrived, so the body's own message_type is what picks the
// decoder. Both arms are read back whole rather than merely non-nil: a
// dispatcher that chose correctly and then decoded with the other type's rules
// would answer a presence as a result with a field or two missing.
func TestDecodeMessageAnswersABodyAsTheTypeItDeclares(t *testing.T) {
	eventID := uuid.MustParse("5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f")
	photoID := uuid.MustParse("b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d")

	t.Run("a body declaring a presence comes back as the presence arm", func(t *testing.T) {
		message, err := DecodeMessage(readFixture(t, "presence_valid.json"))
		if err != nil {
			t.Fatalf("DecodeMessage: %v", err)
		}

		if message.Presence == nil {
			t.Fatal("the presence arm is nil")
		}
		if message.Result != nil {
			t.Error("a result came back for a body that declared a presence")
		}
		if message.Kind() != MessageTypePresence {
			t.Errorf("Kind() = %q, want %q", message.Kind(), MessageTypePresence)
		}
		// A presence answers no job, and it says so. An empty key is the truthful
		// answer, and it is also what keeps a presence out of the ledger, which
		// is keyed by exactly the string a result's key is.
		if message.JobKey() != "" {
			t.Errorf("JobKey() = %q, want an empty key — a presence answers no job", message.JobKey())
		}
		// The photo is what every line on the path to it correlates by, whichever
		// type the message was, so it is read whichever arm is set.
		if message.PhotoID() != photoID {
			t.Errorf("PhotoID() = %s, want %s", message.PhotoID(), photoID)
		}
		if message.Presence.EventID != eventID {
			t.Errorf("EventID = %s, want %s", message.Presence.EventID, eventID)
		}

		// The values are the ones DecodePresence reads, not a second opinion
		// about them.
		want, err := DecodePresence(readFixture(t, "presence_valid.json"))
		if err != nil {
			t.Fatalf("DecodePresence: %v", err)
		}
		if *message.Presence != want {
			t.Errorf("Presence = %+v, want %+v", *message.Presence, want)
		}
	})

	t.Run("a body declaring a result comes back as the result arm", func(t *testing.T) {
		message, err := DecodeMessage(readFixture(t, "result_valid.json"))
		if err != nil {
			t.Fatalf("DecodeMessage: %v", err)
		}

		if message.Result == nil {
			t.Fatal("the result arm is nil")
		}
		if message.Presence != nil {
			t.Error("a presence came back for a body that declared a result")
		}
		if message.Kind() != MessageTypeResult {
			t.Errorf("Kind() = %q, want %q", message.Kind(), MessageTypeResult)
		}
		// The key is the one this service mints from the two ids, which is what a
		// consumer looks the photo's ledger row up by.
		if want := JobKey(eventID, photoID); message.JobKey() != want {
			t.Errorf("JobKey() = %q, want %q", message.JobKey(), want)
		}
		if message.PhotoID() != photoID {
			t.Errorf("PhotoID() = %s, want %s", message.PhotoID(), photoID)
		}

		want, err := DecodeResult(readFixture(t, "result_valid.json"))
		if err != nil {
			t.Fatalf("DecodeResult: %v", err)
		}
		if !reflect.DeepEqual(*message.Result, want) {
			t.Errorf("Result = %+v, want %+v", *message.Result, want)
		}
	})

	t.Run("a zero message declares nothing", func(t *testing.T) {
		// No decoder returns one. A caller that builds a Message by hand and
		// leaves both arms nil gets no kind and no photo rather than a guess at
		// which type it was meant to be.
		var message Message

		if message.Kind() != "" {
			t.Errorf("Kind() = %q, want none", message.Kind())
		}
		if message.JobKey() != "" {
			t.Errorf("JobKey() = %q, want none", message.JobKey())
		}
		if message.PhotoID() != uuid.Nil {
			t.Errorf("PhotoID() = %s, want none", message.PhotoID())
		}
	})
}

// ── the bodies no fixture can hold ────────────────────────────────────────────

func TestUnfixturedBodiesAreRefused(t *testing.T) {
	validJob := string(readFixture(t, "job_valid.json"))
	eventID := uuid.MustParse("5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f")

	cases := []bodyCase{
		// Not one JSON object.
		{"a truncated body", []byte(`{"schema_version": "1.0", "job_key": "evt:5f0c1f2e`), decodeJob, "invalid_message", ""},
		{"an empty body", nil, decodeJob, "invalid_message", ""},
		{"a JSON null body", []byte("null"), decodeJob, "invalid_message", ""},
		{"a scalar body", []byte(`"a job"`), decodeJob, "invalid_message", ""},
		{"an array body", []byte(`[]`), decodeJob, "invalid_message", ""},
		{"two messages in one body", []byte(validJob + validJob), decodeJob, "invalid_message", ""},

		// The version is read before the rest of the message, so a body without
		// one is an unknown contract rather than a list of missing fields.
		{"a job with no schema_version", mutate(t, "job_valid.json", func(m map[string]any) {
			delete(m, "schema_version")
		}), decodeJob, "unknown_schema_version", "schema_version"},
		{"a result with no schema_version", mutate(t, "result_valid.json", func(m map[string]any) {
			delete(m, "schema_version")
		}), decodeResult, "unknown_schema_version", "schema_version"},

		// The type is required too, and it is read next — before the
		// unknown-field check and before any field of the message — so a body is
		// answered as the type it declares. One that says it is the other
		// direction's message is refused for that alone, where reading it with
		// the wrong decoder would report it as a message missing the fields this
		// direction has and carrying five it has no place for.
		{"a job with no message_type", mutate(t, "job_valid.json", func(m map[string]any) {
			delete(m, "message_type")
		}), decodeJob, "invalid_message", "message_type"},
		{"a result with no message_type", mutate(t, "result_valid.json", func(m map[string]any) {
			delete(m, "message_type")
		}), decodeResult, "invalid_message", "message_type"},
		{"a result read as a job", readFixture(t, "result_valid.json"), decodeJob, "invalid_message", "message_type"},
		{"a job read as a result", readFixture(t, "job_valid.json"), decodeResult, "invalid_message", "message_type"},
		{"a result declaring a presence", mutate(t, "result_valid.json", func(m map[string]any) {
			m["message_type"] = MessageTypePresence
		}), decodeResult, "invalid_message", "message_type"},
		{"a presence read as a result", readFixture(t, "presence_valid.json"), decodeResult, "invalid_message", "message_type"},
		{"a result read as a presence", readFixture(t, "result_valid.json"), decodePresence, "invalid_message", "message_type"},
		{"a presence with no message_type", mutate(t, "presence_valid.json", func(m map[string]any) {
			delete(m, "message_type")
		}), decodePresence, "invalid_message", "message_type"},

		// The dispatcher owns two of the four names rather than one, and the two
		// it does not own are refused by name exactly as a single-type decoder
		// refuses the other direction's message. A scan request never rides this
		// queue at all; a job rides the other one.
		{"a job on the results queue", readFixture(t, "job_valid.json"), decodeMessage, "invalid_message", "message_type"},
		{"a scan request on the results queue", mutate(t, "presence_valid.json", func(m map[string]any) {
			m["message_type"] = MessageTypeScanRequest
		}), decodeMessage, "invalid_message", "message_type"},
		{"a results body naming a type no message has", mutate(t, "presence_valid.json", func(m map[string]any) {
			m["message_type"] = "photo"
		}), decodeMessage, "invalid_message", "message_type"},
		// The two members the dispatcher reads for itself before it can choose:
		// without a version there is no contract to read the body against, and
		// without a type there is nothing to dispatch on.
		{"a results body with no schema_version", mutate(t, "presence_valid.json", func(m map[string]any) {
			delete(m, "schema_version")
		}), decodeMessage, "unknown_schema_version", "schema_version"},
		{"a results body with no message_type", mutate(t, "presence_valid.json", func(m map[string]any) {
			delete(m, "message_type")
		}), decodeMessage, "invalid_message", "message_type"},

		// The dispatcher picks a decoder and hands it the whole body, so the
		// decoder's own rules are the only rules — a presence wearing a result's
		// declaration is read as a result, and fails on the fields it carries
		// that a result has no place for.
		{"a presence body claiming to be a result", mutate(t, "presence_valid.json", func(m map[string]any) {
			m["message_type"] = MessageTypeResult
		}), decodeMessage, "invalid_message", "distance"},

		// Every field is required, and the ones no fixture drops.
		{"a job with no enqueued_at", mutate(t, "job_valid.json", func(m map[string]any) {
			delete(m, "enqueued_at")
		}), decodeJob, "invalid_message", "enqueued_at"},
		{"a result with no matches", mutate(t, "result_valid.json", func(m map[string]any) {
			delete(m, "matches")
		}), decodeResult, "invalid_message", "matches"},
		{"a result with no error", mutate(t, "result_valid.json", func(m map[string]any) {
			delete(m, "error")
		}), decodeResult, "invalid_message", "error"},

		// An id the contract says is a UUID, that is not one.
		{"an event_id that is not a UUID", mutate(t, "job_valid.json", func(m map[string]any) {
			m["event_id"] = "event-1"
		}), decodeJob, "invalid_message", "event_id"},
		{"a user_id that is not a UUID", mutate(t, "result_valid.json", func(m map[string]any) {
			firstMatch(t, m)["user_id"] = "user-1"
		}), decodeResult, "invalid_message", "matches.0.user_id"},

		// A job_key this service did not mint: every key in the system is one
		// JobKey built, so one that does not parse came from somewhere else.
		{"a job_key that is not the one this service mints", mutate(t, "job_valid.json", func(m map[string]any) {
			m["job_key"] = "photo:b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d/evt:5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f"
		}), decodeJob, "invalid_message", "job_key"},
		{"a job_key missing its photo half", mutate(t, "job_valid.json", func(m map[string]any) {
			m["job_key"] = "evt:5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f"
		}), decodeJob, "invalid_message", "job_key"},
		{"a job_key naming another photo than the message does", mutate(t, "job_valid.json", func(m map[string]any) {
			other := uuid.MustParse("11111111-2222-4333-8444-555555555555")
			m["job_key"] = JobKey(eventID, other)
		}), decodeJob, "invalid_message", "job_key"},
		{"a result whose job_key answers a different job", mutate(t, "result_valid.json", func(m map[string]any) {
			m["photo_id"] = "11111111-2222-4333-8444-555555555555"
		}), decodeResult, "invalid_message", "job_key"},

		// Unknown members, at the top level and inside a match. `confidence` is
		// the one that matters most: distance and confidence rank in opposite
		// directions, so a body carrying one is a body whose score would be read
		// backwards.
		{"a result carrying confidence", mutate(t, "result_valid.json", func(m map[string]any) {
			m["confidence"] = 0.97
		}), decodeResult, "invalid_message", "confidence"},
		{"a match carrying confidence", mutate(t, "result_valid.json", func(m map[string]any) {
			firstMatch(t, m)["confidence"] = 0.97
		}), decodeResult, "invalid_message", "matches.0.confidence"},
		{"a match carrying an embedding", mutate(t, "result_valid.json", func(m map[string]any) {
			firstMatch(t, m)["embedding"] = []any{0.5, 0.5}
		}), decodeResult, "invalid_message", "matches.0.embedding"},

		// A decoder's unknown-field check matches names case-insensitively, so
		// a renamed key would be read as the field it resembles; this compares
		// keys exactly instead.
		{"a key spelled in the wrong case", mutate(t, "job_valid.json", func(m map[string]any) {
			m["EVENT_ID"] = m["event_id"]
			delete(m, "event_id")
		}), decodeJob, "invalid_message", "EVENT_ID"},

		// A match that is not an object, and a matches that is not a list.
		{"a match that is not an object", mutate(t, "result_valid.json", func(m map[string]any) {
			m["matches"] = []any{1}
		}), decodeResult, "invalid_message", "matches.0"},
		{"a matches that is null", mutate(t, "result_valid.json", func(m map[string]any) {
			m["matches"] = nil
		}), decodeResult, "invalid_message", "matches"},

		// The two numbers a result carries are bounded, and neither bound is a
		// product limit. A count beyond what a photograph can hold is stored in a
		// column with no check constraint; a timestamp that outranks every later
		// result for its job key cannot be corrected by one.
		{"a result with a negative count of faces", mutate(t, "result_valid.json", func(m map[string]any) {
			m["faces_detected"] = -1
		}), decodeResult, "invalid_message", "faces_detected"},
		{"a processed_at in milliseconds", mutate(t, "result_valid.json", func(m map[string]any) {
			m["processed_at"] = 1750000000000
		}), decodeResult, "invalid_message", "processed_at"},
		{"a processed_at in nanoseconds", mutate(t, "result_valid.json", func(m map[string]any) {
			m["processed_at"] = 1750000000000000000
		}), decodeResult, "invalid_message", "processed_at"},
		{"a processed_at before this contract existed", mutate(t, "result_valid.json", func(m map[string]any) {
			m["processed_at"] = 0
		}), decodeResult, "invalid_message", "processed_at"},
		{"a processed_at in the future", mutate(t, "result_valid.json", func(m map[string]any) {
			m["processed_at"] = time.Now().Add(48 * time.Hour).Unix()
		}), decodeResult, "invalid_message", "processed_at"},

		// A presence is the results queue's other message: the peer publishes one
		// for each stored event face a retroactive scan finds a newly registered
		// user in. Every member it carries is required, exactly as a result's are.
		{"a presence with no event_id", mutate(t, "presence_valid.json", func(m map[string]any) {
			delete(m, "event_id")
		}), decodePresence, "invalid_message", "event_id"},
		{"a presence with no photo_id", mutate(t, "presence_valid.json", func(m map[string]any) {
			delete(m, "photo_id")
		}), decodePresence, "invalid_message", "photo_id"},
		{"a presence with no user_id", mutate(t, "presence_valid.json", func(m map[string]any) {
			delete(m, "user_id")
		}), decodePresence, "invalid_message", "user_id"},
		{"a presence with no distance", mutate(t, "presence_valid.json", func(m map[string]any) {
			delete(m, "distance")
		}), decodePresence, "invalid_message", "distance"},
		{"a presence with no matched_at", mutate(t, "presence_valid.json", func(m map[string]any) {
			delete(m, "matched_at")
		}), decodePresence, "invalid_message", "matched_at"},
		{"a presence whose user_id is not a UUID", mutate(t, "presence_valid.json", func(m map[string]any) {
			m["user_id"] = "user-1"
		}), decodePresence, "invalid_message", "user_id"},

		// A presence has no job_key to be keyed by and no confidence to be ranked
		// by. The key exists so a consumer resolves the photo behind a message by
		// looking it up, and a presence already carries the photo's id; distance
		// and confidence rank in opposite directions, so a body carrying the
		// second would be read backwards.
		{"a presence carrying a job_key", mutate(t, "presence_valid.json", func(m map[string]any) {
			m["job_key"] = JobKey(eventID, uuid.MustParse("b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d"))
		}), decodePresence, "invalid_message", "job_key"},
		{"a presence carrying a confidence", mutate(t, "presence_valid.json", func(m map[string]any) {
			m["confidence"] = 0.9
		}), decodePresence, "invalid_message", "confidence"},

		// The two numbers a presence carries are the same two kinds a result's
		// are: a distance that is a finite number, and a timestamp in Unix
		// seconds. All three floats that are not numbers serialise to null, a
		// body this parser refuses, so a presence carrying one could not be read
		// back off the queue.
		{"a presence whose distance is null", mutate(t, "presence_valid.json", func(m map[string]any) {
			m["distance"] = nil
		}), decodePresence, "invalid_message", "distance"},
		{"a presence whose distance overflows to +Inf", withLiteral(t, "presence_valid.json", "0.24", "1e999"), decodePresence, "invalid_message", "distance"},
		{"a presence whose distance is a string that reads like a number", withLiteral(t, "presence_valid.json", "0.24", `"0.24"`), decodePresence, "invalid_message", "distance"},
		{"a presence whose distance is a boolean", withLiteral(t, "presence_valid.json", "0.24", "true"), decodePresence, "invalid_message", "distance"},

		// matched_at is held to the bound processed_at is: a value in
		// milliseconds or nanoseconds is the wrong unit, and one past the clock
		// skew is the wrong moment.
		{"a matched_at in milliseconds", mutate(t, "presence_valid.json", func(m map[string]any) {
			m["matched_at"] = 1750000000000
		}), decodePresence, "invalid_message", "matched_at"},
		{"a matched_at in nanoseconds", mutate(t, "presence_valid.json", func(m map[string]any) {
			m["matched_at"] = 1750000000000000000
		}), decodePresence, "invalid_message", "matched_at"},
		{"a matched_at before this contract existed", mutate(t, "presence_valid.json", func(m map[string]any) {
			m["matched_at"] = 0
		}), decodePresence, "invalid_message", "matched_at"},
		{"a matched_at in the future", mutate(t, "presence_valid.json", func(m map[string]any) {
			m["matched_at"] = time.Now().Add(48 * time.Hour).Unix()
		}), decodePresence, "invalid_message", "matched_at"},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.decode(tt.body)
			if err == nil {
				t.Fatalf("accepted, want %s on %q", tt.want, tt.field)
			}

			refusal := mustRefusal(t, err)
			if refusal.Code != tt.want {
				t.Errorf("code = %q, want %q (%v)", refusal.Code, tt.want, refusal)
			}
			if refusal.Field != tt.field {
				t.Errorf("field = %q, want %q (%v)", refusal.Field, tt.field, refusal)
			}
		})
	}
}

// TestANonFiniteDistanceIsRefused covers the three floats that are not numbers.
//
// NaN and both infinities serialise to null, which this parser refuses, so a
// match carrying one could not be read back off the queue — after the peer had
// already recorded the job as finished. JSON cannot spell either literal: the
// bodies below spell them anyway, and every one is refused.
// TestALargeFaceCountIsAccepted covers the asymmetry between the two numeric
// fields a result carries.
//
// faces_detected is refused when it is negative and accepted however large it is.
// The producer's half of the contract bounds it not at all, and a refusal here is
// permanent — the message goes to the dead-letter queue and the photo never
// leaves `queued` — so a ceiling invented on this side could lose a result the
// peer considers valid. A count that is merely large is an odd number in a
// listing, which is the cheaper mistake by a wide margin.
func TestALargeFaceCountIsAccepted(t *testing.T) {
	const many = int64(1) << 40

	result, err := DecodeResult(mutate(t, "result_valid.json", func(m map[string]any) {
		m["faces_detected"] = many
	}))
	if err != nil {
		t.Fatalf("a count of %d was refused, and a refusal is permanent: %v", many, err)
	}
	if result.FacesDetected != many {
		t.Errorf("faces_detected = %d, want %d", result.FacesDetected, many)
	}
}

func TestANonFiniteDistanceIsRefused(t *testing.T) {
	cases := []bodyCase{
		// What NaN, +Inf and -Inf each serialise to.
		{"null", withLiteral(t, "result_valid.json", "0.18", "null"), decodeResult, "invalid_message", "matches.0.distance"},
		// A literal that overflows the float64 the field decodes into.
		{"a number that overflows to +Inf", withLiteral(t, "result_valid.json", "0.18", "1e999"), decodeResult, "invalid_message", "matches.0.distance"},
		{"a number that overflows to -Inf", withLiteral(t, "result_valid.json", "0.18", "-1e999"), decodeResult, "invalid_message", "matches.0.distance"},
		// Not JSON, so refused before any field is read.
		{"the NaN literal", withLiteral(t, "result_valid.json", "0.18", "NaN"), decodeResult, "invalid_message", ""},
		{"the Infinity literal", withLiteral(t, "result_valid.json", "0.18", "Infinity"), decodeResult, "invalid_message", ""},
		{"the -Infinity literal", withLiteral(t, "result_valid.json", "0.18", "-Infinity"), decodeResult, "invalid_message", ""},
		// Values of another type entirely: a distance is a number and never a
		// string that reads like one.
		{"a string that reads like a number", withLiteral(t, "result_valid.json", "0.18", `"0.18"`), decodeResult, "invalid_message", "matches.0.distance"},
		{"a boolean", withLiteral(t, "result_valid.json", "0.18", "true"), decodeResult, "invalid_message", "matches.0.distance"},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.decode(tt.body)
			if err == nil {
				t.Fatal("a distance that is not a finite number was accepted")
			}

			refusal := mustRefusal(t, err)
			if refusal.Code != tt.want {
				t.Errorf("code = %q, want %q (%v)", refusal.Code, tt.want, refusal)
			}
			if refusal.Field != tt.field {
				t.Errorf("field = %q, want %q (%v)", refusal.Field, tt.field, refusal)
			}
			// Nothing the sender wrote reaches the failure: the literal is not
			// carried back.
			if strings.Contains(refusal.Error(), "e999") || strings.Contains(refusal.Error(), "Infinity") || strings.Contains(refusal.Error(), "NaN") {
				t.Errorf("%v repeats the value it refused", refusal)
			}
		})
	}
}

// ── what a refusal may say ────────────────────────────────────────────────────

// TestAnUnrecognisedVersionIsEchoedOnlyWhenItIsAVersion is the rule a rolling
// deploy depends on: an operator has to be able to read the version a producer
// sent, and a field's name says nothing about what a sender put in it.
func TestAnUnrecognisedVersionIsEchoedOnlyWhenItIsAVersion(t *testing.T) {
	cases := []struct {
		name    string
		version string // the JSON literal the body declares
		want    string // a phrase the refusal must carry
		absent  string // a phrase it must not, when set
	}{
		{"a version one minor ahead", `"1.1"`, `"1.1"`, ""},
		{"a major bump", `"2.0"`, `"2.0"`, ""},
		{"a v-prefix", `"v3.1"`, `"v3.1"`, ""},
		{"a release candidate", `"1.2.0-rc1"`, `"1.2.0-rc1"`, ""},
		{"a build suffix", `"1.0.0+build7"`, `"1.0.0+build7"`, ""},
		{"a bare integer", `"10"`, `"10"`, ""},
		{"a URL", `"https://user:s3cr3t-p4ssword@example.test/1.0"`, "a string that is not a version", "s3cr3t-p4ssword"},
		{"a sentence", `"a sentence the sender wrote"`, "a string that is not a version", "a sentence the sender wrote"},
		{"an object", `{"image_base64": "iVBORw0KGgo="}`, "a JSON dict", "iVBORw0KGgo="},
		{"a list", `[1, 2]`, "a JSON list", ""},
		{"a bool", `true`, "a JSON bool", ""},
		{"an integer", `7`, "a JSON number", ""},
		{"a float", `1.5`, "a JSON number", ""},
		{"a bool", `true`, "a JSON bool", ""},
		{"null", `null`, "none", ""},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			body := withLiteral(t, "job_valid.json", `"1.0"`, tt.version)

			err := decodeJob(body)
			if err == nil {
				t.Fatal("a version this service does not speak was accepted")
			}

			refusal := mustRefusal(t, err)
			if refusal.Code != "unknown_schema_version" {
				t.Errorf("code = %q, want unknown_schema_version (%v)", refusal.Code, refusal)
			}
			if refusal.Field != "schema_version" {
				t.Errorf("field = %q, want schema_version (%v)", refusal.Field, refusal)
			}
			if !strings.Contains(refusal.Error(), tt.want) {
				t.Errorf("%v does not mention %q", refusal, tt.want)
			}
			if tt.absent != "" && strings.Contains(refusal.Error(), tt.absent) {
				t.Errorf("%v carries %q, which is caller text", refusal, tt.absent)
			}
			if len(refusal.Error()) > maxSentence {
				t.Errorf("the failure is %d characters, want at most %d", len(refusal.Error()), maxSentence)
			}
		})
	}

	t.Run("a version-shaped value is cut at its own bound", func(t *testing.T) {
		version := `"1.` + strings.Repeat("0", 200_000) + `"`

		refusal := mustRefusal(t, decodeJob(withLiteral(t, "job_valid.json", `"1.0"`, version)))

		if len(refusal.Error()) > maxSentence {
			t.Errorf("the failure is %d characters, want at most %d", len(refusal.Error()), maxSentence)
		}
	})
}

func TestARefusalIsBoundedAndNeverCarriesTheBody(t *testing.T) {
	t.Run("a key too long to be a name is cut", func(t *testing.T) {
		// A name is caller text like any other value, and a five-thousand
		// character one is a payload wearing a name.
		key := strings.Repeat("K", 5_000)
		body := mutate(t, "result_valid.json", func(m map[string]any) {
			m[key] = 1
		})

		refusal := mustRefusal(t, decodeResult(body))

		if len(refusal.Error()) > maxSentence {
			t.Errorf("the failure is %d characters, want at most %d", len(refusal.Error()), maxSentence)
		}
		if strings.Contains(refusal.Error(), key[:64]) {
			t.Error("the refusal repeats the key instead of naming it")
		}
		if len([]rune(refusal.Field)) > maxFieldName+3 {
			t.Errorf("field = %q, want one cut at %d characters", refusal.Field, maxFieldName)
		}
		if !strings.HasPrefix(refusal.Field, "KKK") {
			t.Errorf("field = %q, want the name the sender chose, cut", refusal.Field)
		}
	})

	t.Run("the photo the body carries is not repeated", func(t *testing.T) {
		body := readFixture(t, "job_base64_image.json")

		var decoded map[string]any
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Fatalf("decode fixture: %v", err)
		}
		secret, ok := decoded["image_base64"].(string)
		if !ok {
			t.Fatal("the fixture no longer carries a base64 image")
		}

		refusal := mustRefusal(t, decodeJob(body))

		if strings.Contains(refusal.Error(), secret) {
			t.Error("the refusal carries the image back")
		}
		if !strings.Contains(refusal.Error(), "image_base64") {
			t.Error("the refusal does not name the field that failed")
		}
	})

	t.Run("the credentials in a signed URL are not repeated", func(t *testing.T) {
		refusal := mustRefusal(t, decodeJob(readFixture(t, "job_signed_url_in_object_key.json")))

		for _, secret := range []string{"https://", "X-Amz-Signature", "X-Amz-Credential", "AKIAIOSFODNN7EXAMPLE"} {
			if strings.Contains(refusal.Error(), secret) {
				t.Errorf("the refusal carries %q out of the body", secret)
			}
		}
	})

	t.Run("a URL under message_type is not repeated", func(t *testing.T) {
		// The type is the one field a refusal could be tempted to quote, because
		// the vocabulary it is held to is four fixed names and a reader would
		// like to know which one arrived. It is still a position a sender fills:
		// this fixture holds a presigned URL there, credentials and all, and
		// nothing of it comes back.
		refusal := mustRefusal(t, decodeJob(readFixture(t, "job_unknown_message_type.json")))

		for _, secret := range []string{"https://", "X-Amz-Signature", "X-Amz-Credential", "AKIAIOSFODNN7EXAMPLE"} {
			if strings.Contains(refusal.Error(), secret) {
				t.Errorf("the refusal carries %q out of the body", secret)
			}
		}
	})

	t.Run("a URL under message_type is not repeated by the dispatcher", func(t *testing.T) {
		// The dispatcher is the one reader that holds a type it does not own up
		// to the two it does — it has to read the field to choose between them —
		// so it is the one that could report the value it read. It names the pair
		// instead, and nothing of the URL comes back.
		refusal := mustRefusal(t, decodeMessage(readFixture(t, "job_unknown_message_type.json")))

		if refusal.Code != "invalid_message" || refusal.Field != "message_type" {
			t.Errorf("refusal = %v, want invalid_message on message_type", refusal)
		}
		if !strings.Contains(refusal.Error(), `must be "result" or "presence"`) {
			t.Errorf("%v does not name the two types this queue carries", refusal)
		}
		for _, secret := range []string{"https://", "X-Amz-Signature", "X-Amz-Credential", "AKIAIOSFODNN7EXAMPLE"} {
			if strings.Contains(refusal.Error(), secret) {
				t.Errorf("the refusal carries %q out of the body", secret)
			}
		}
	})
}

// ── the key, and the way out ──────────────────────────────────────────────────

func TestJobKeyIsTheTwoIdsItIsBuiltFrom(t *testing.T) {
	eventID := uuid.MustParse("5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f")
	photoID := uuid.MustParse("b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d")

	key := JobKey(eventID, photoID)
	want := "evt:" + eventID.String() + "/photo:" + photoID.String()
	if key != want {
		t.Fatalf("JobKey = %q, want %q", key, want)
	}
	// The key this builds is the one the decoder accepts, which is what keeps
	// the producer and this check from drifting apart.
	if err := checkJobKey(key, eventID, photoID); err != nil {
		t.Errorf("checkJobKey(%q) = %v, want it accepted", key, err)
	}
	// A key is held to exactly what JobKey builds: another spelling of the same
	// UUID is a different string, and a lookup by it would find nothing.
	braced := "evt:{" + eventID.String() + "}/photo:" + photoID.String()
	if err := checkJobKey(braced, eventID, photoID); err == nil {
		t.Errorf("checkJobKey(%q) accepted a key that is not the one JobKey builds", braced)
	}
}

func TestEncodeJobRoundTrips(t *testing.T) {
	eventID := uuid.MustParse("5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f")
	photoID := uuid.MustParse("b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d")
	job := Job{
		MessageType:   MessageTypeJob,
		SchemaVersion: SchemaVersion,
		JobKey:        JobKey(eventID, photoID),
		EventID:       eventID,
		PhotoID:       photoID,
		Bucket:        "smartdrive-event-photos",
		ObjectKey:     "events/" + eventID.String() + "/" + photoID.String() + ".jpg",
		EnqueuedAt:    1730000000,
	}

	body, err := EncodeJob(job)
	if err != nil {
		t.Fatalf("EncodeJob: %v", err)
	}

	decoded, err := DecodeJob(body)
	if err != nil {
		t.Fatalf("the encoder produced a body the decoder refuses: %v", err)
	}
	if !reflect.DeepEqual(job, decoded) {
		t.Errorf("EncodeJob → DecodeJob = %+v, want %+v", decoded, job)
	}

	// Exactly the contract's members, no more: an encoded job carrying anything
	// else would be a message the peer refuses.
	var members map[string]json.RawMessage
	if err := json.Unmarshal(body, &members); err != nil {
		t.Fatalf("decode the encoded job: %v", err)
	}
	var encoded []string
	for name := range members {
		encoded = append(encoded, name)
	}
	sort.Strings(encoded)
	want := append([]string(nil), jobFields...)
	sort.Strings(want)
	if !reflect.DeepEqual(encoded, want) {
		t.Errorf("encoded members = %v, want %v", encoded, want)
	}
}

func TestEncodeJobRefusesAJobItWouldNotConsume(t *testing.T) {
	// A job cannot be published carrying a signed URL: the fetch would go
	// wherever the URL points, with the credentials the message carried.
	job := Job{
		MessageType:   MessageTypeJob,
		SchemaVersion: SchemaVersion,
		JobKey:        JobKey(uuid.MustParse("5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f"), uuid.MustParse("b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d")),
		EventID:       uuid.MustParse("5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f"),
		PhotoID:       uuid.MustParse("b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d"),
		Bucket:        "https://s3.us-west-004.backblazeb2.com/smartdrive-event-photos",
		ObjectKey:     "events/5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f.jpg",
		EnqueuedAt:    1730000000,
	}

	body, err := EncodeJob(job)
	if err == nil {
		t.Fatal("EncodeJob published a job carrying a signed URL")
	}
	if body != nil {
		t.Errorf("EncodeJob returned a body alongside its error: %s", body)
	}

	refusal := mustRefusal(t, err)
	if refusal.Code != "invalid_message" || refusal.Field != "bucket" {
		t.Errorf("refusal = %v, want invalid_message on bucket", refusal)
	}
}

// ── the fixtures and this module stay in step ─────────────────────────────────

func TestAnEmptyLocationIsRefused(t *testing.T) {
	// A required field that is present but empty is the one shape a presence
	// check alone lets through, and it is the shape that produces a job nobody
	// can act on: the peer is told to fetch an object from no bucket.
	for _, field := range []string{"bucket", "object_key"} {
		t.Run(field+" is empty", func(t *testing.T) {
			body := mutate(t, "job_valid.json", func(job map[string]any) {
				job[field] = ""
			})

			refusal := mustRefusal(t, decodeJob(body))
			if refusal.Field != field {
				t.Errorf("refusal names %q, want %q", refusal.Field, field)
			}
		})
	}
}

func TestEveryFixtureIsCoveredByThisModule(t *testing.T) {
	// A fixture nothing reads is a claim nothing checks — and the reverse: a
	// case naming a file that is not there is a test that never runs.
	onDisk, err := filepath.Glob(filepath.Join(fixtureDir, "*.json"))
	if err != nil {
		t.Fatalf("glob %s: %v", fixtureDir, err)
	}
	if len(onDisk) == 0 {
		t.Fatalf("no fixtures under %s", fixtureDir)
	}

	covered := make(map[string]bool, len(fixtureCases))
	for _, tt := range fixtureCases {
		if covered[tt.file] {
			t.Errorf("%s is asserted by more than one case", tt.file)
		}
		covered[tt.file] = true
	}

	for _, path := range onDisk {
		if name := filepath.Base(path); !covered[name] {
			t.Errorf("%s is on disk but no case reads it", name)
		}
	}
}

// ── one correlation rule, two decoders ────────────────────────────────────────

// TestBothDecodersRefuseTheSameCorrelationAlike is the guard on the triple both
// messages carry: job_key and the two ids it is built from.
//
// The body it builds holds exactly the four members the job and the result
// share, so the same bytes reach both decoders' correlation block, and neither
// has reached a field of its own when they do. A malformed triple must then
// draw one refusal from both — same code, same field, same sentence — because
// the two copies of the rule fail in one direction only: the queue that accepts
// the body is the one that records a result under a key no photo is stored
// against.
func TestBothDecodersRefuseTheSameCorrelationAlike(t *testing.T) {
	const (
		eventID = "5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f"
		photoID = "b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d"
		otherID = "11111111-2222-4333-8444-555555555555"
	)

	// correlationBody is those four members and nothing else: both decoders
	// read it the same way as far as the correlation block, which is what makes
	// a difference between their refusals a difference in that block.
	correlationBody := func(change func(map[string]any)) []byte {
		body := map[string]any{
			"schema_version": SchemaVersion,
			"job_key":        JobKey(uuid.MustParse(eventID), uuid.MustParse(photoID)),
			"event_id":       eventID,
			"photo_id":       photoID,
		}
		change(body)

		out, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("encode the correlation body: %v", err)
		}
		return out
	}

	cases := []struct {
		name   string
		change func(map[string]any)
		field  string // the member both decoders must name
	}{
		{"a job_key that is absent", func(m map[string]any) {
			delete(m, "job_key")
		}, "job_key"},
		{"a job_key that is null", func(m map[string]any) {
			m["job_key"] = nil
		}, "job_key"},
		{"a job_key that is not a string", func(m map[string]any) {
			m["job_key"] = map[string]any{"evt": eventID}
		}, "job_key"},
		{"a job_key the ids beside it do not build", func(m map[string]any) {
			m["job_key"] = JobKey(uuid.MustParse(otherID), uuid.MustParse(photoID))
		}, "job_key"},
		{"a job_key written the other way round", func(m map[string]any) {
			m["job_key"] = "photo:" + photoID + "/evt:" + eventID
		}, "job_key"},
		{"an event_id that is absent", func(m map[string]any) {
			delete(m, "event_id")
		}, "event_id"},
		{"an event_id that is not a UUID", func(m map[string]any) {
			m["event_id"] = "event-1"
		}, "event_id"},
		{"a photo_id that is not a UUID", func(m map[string]any) {
			m["photo_id"] = "photo-1"
		}, "photo_id"},
		{"a photo_id that is a number", func(m map[string]any) {
			m["photo_id"] = 7
		}, "photo_id"},
		// Both read the ids before they hold the key to them, so a body wrong
		// in both ways is refused for the id on both sides.
		{"an unreadable event_id beside a job_key that does not match it", func(m map[string]any) {
			m["job_key"] = JobKey(uuid.MustParse(otherID), uuid.MustParse(photoID))
			m["event_id"] = "event-1"
		}, "event_id"},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			body := correlationBody(tt.change)

			jobRefusal := mustRefusal(t, decodeJob(body))
			resultRefusal := mustRefusal(t, decodeResult(body))

			if jobRefusal.Field != tt.field || resultRefusal.Field != tt.field {
				t.Errorf("fields = %q (job) and %q (result), want %q",
					jobRefusal.Field, resultRefusal.Field, tt.field)
			}
			if jobRefusal.Error() != resultRefusal.Error() {
				t.Errorf("the same body draws two refusals:\n  job:    %v\n  result: %v",
					jobRefusal, resultRefusal)
			}
		})
	}
}
