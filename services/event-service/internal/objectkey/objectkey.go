// Package objectkey holds the bucket key convention for photo objects.
//
// The convention lives in one place because it is a contract with the
// face-recognition service and with whatever has already been written into the
// bucket: events/<event_id>/<photo_id>.<ext> for an original, and
// events/<event_id>/thumbnails/<photo_id>.jpg for its downscaled copy.
//
// Three callers need it, and one of them is the reason it cannot live beside any
// single one of them: the request that signs an upload, the gate that refuses
// one, and the delete that has to name a thumbnail no row ever recorded.
package objectkey

import (
	"fmt"

	"github.com/google/uuid"
)

const (
	// Prefix is the first segment of every key this service writes.
	Prefix = "events"

	// DefaultExtension is what a key carries until the client says what it
	// uploaded. The extension is a hint for a human reading the bucket: the
	// format that counts is the one sniffed from the stored bytes, and that is
	// what CompleteUpload decides on.
	DefaultExtension = "jpg"
)

// Original builds a photo's object key.
func Original(eventID, photoID uuid.UUID, extension string) string {
	return fmt.Sprintf("%s/%s/%s.%s", Prefix, eventID, photoID, extension)
}

// Cover builds the key of one cover upload. The upload id is generated per upload,
// so a key is never reused and a link can only ever write its own object. The
// extension is only a label, as it is for a photo.
func Cover(eventID, uploadID uuid.UUID) string {
	return fmt.Sprintf("%s/%s/covers/%s.%s", Prefix, eventID, uploadID, DefaultExtension)
}

// Thumbnail builds the key of a photo's downscaled copy, under its own prefix so
// the two are separable in the bucket and neither can be mistaken for the other.
//
// The key is derived rather than stored, so a thumbnail that landed but was
// never confirmed is named by nothing in the database — which is why the delete
// that cleans up an event has to build it here as well.
func Thumbnail(eventID, photoID uuid.UUID) string {
	return fmt.Sprintf("%s/%s/thumbnails/%s.jpg", Prefix, eventID, photoID)
}
