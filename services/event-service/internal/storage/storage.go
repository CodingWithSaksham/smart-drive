// Package storage talks to the S3-compatible object store that holds event
// photos — Backblaze B2 in production, LocalStack in development.
//
// Uploads never pass through this service: the browser POSTs the bytes straight
// to a presigned form, and this package only hands out the signature, reads an
// object's head, and deletes. A separate face-recognition service reads the
// same bucket, so the job contract carries a bare bucket name and a bare object
// key — never a URL and never credentials.
//
// Nothing here logs: presigned URLs and credentials are secrets and must not
// reach a log sink.
package storage

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
)

// ErrObjectNotFound is the contract's sentinel, re-exported so a caller that
// already imports this package can name it without reaching into interfaces.
var ErrObjectNotFound = interfaces.ErrObjectNotFound

// Settings is everything the store needs, handed in rather than read from the
// environment so the package stays testable and the config layer stays the only
// place that reads env vars.
type Settings struct {
	Endpoint string // B2_ENDPOINT_URL; empty means the AWS default chain
	// PublicEndpoint is B2_PUBLIC_ENDPOINT_URL: the host presigned URLs are
	// signed for when the browser cannot reach Endpoint (development, where
	// Endpoint is a compose-internal name). Empty means presign with Endpoint.
	PublicEndpoint  string
	Region          string // B2_REGION
	AccessKeyID     string // empty means the SDK credential chain (LocalStack/tests)
	SecretAccessKey string
	UploadURLTTL    time.Duration
	MaxUploadBytes  int64
}

// PresignedUpload moved to internal/interfaces: it is part of the contract the
// handlers depend on, so the interface package owns it and this package returns
// that type rather than a lookalike of its own.
//
// Store is an S3-compatible object store.
//
// The assertion makes a signature drift between this package and the contract a
// compile error rather than a surprise at the call site.
var _ interfaces.Blobs = (*Store)(nil)

type Store struct {
	client         *s3.Client
	presign        *s3.PresignClient
	uploadURLTTL   time.Duration
	maxUploadBytes int64
}

/*
New builds a store from settings.

Args:

	ctx (context.Context): Context for the AWS config load
	settings (Settings): Endpoint, region, bucket, credentials and limits

Returns:

	*Store: Ready store
	error: Configuration or credential-chain error
*/
func New(ctx context.Context, settings Settings) (*Store, error) {
	if settings.Region == "" {
		return nil, errors.New("storage: region is required")
	}
	if settings.UploadURLTTL <= 0 {
		return nil, errors.New("storage: upload URL TTL must be positive")
	}

	loadOptions := []func(*config.LoadOptions) error{config.WithRegion(settings.Region)}
	if settings.AccessKeyID != "" {
		loadOptions = append(loadOptions, config.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(settings.AccessKeyID, settings.SecretAccessKey, "")))
	}

	cfg, err := config.LoadDefaultConfig(ctx, loadOptions...)
	if err != nil {
		return nil, fmt.Errorf("load AWS config: %w", err)
	}

	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		// B2 does not return response checksums, so every ranged read would
		// otherwise log a debug line about skipping validation.
		o.DisableLogOutputChecksumValidationSkipped = true
		if settings.Endpoint != "" {
			o.BaseEndpoint = aws.String(settings.Endpoint)
			// B2 and LocalStack address the bucket in the path; the SDK's
			// default virtual-host style would need DNS for the bucket name.
			o.UsePathStyle = true
		}
	})

	// The host is part of the signature, so the URL has to be signed for the
	// host the browser will send it to; rewriting it afterwards would break it.
	var presignOptions []func(*s3.PresignOptions)
	if settings.PublicEndpoint != "" {
		presignOptions = append(presignOptions, func(o *s3.PresignOptions) {
			o.ClientOptions = append(o.ClientOptions, func(c *s3.Options) {
				c.BaseEndpoint = aws.String(settings.PublicEndpoint)
				c.UsePathStyle = true
			})
		})
	}

	return &Store{
		client:         client,
		presign:        s3.NewPresignClient(client, presignOptions...),
		uploadURLTTL:   settings.UploadURLTTL,
		maxUploadBytes: settings.MaxUploadBytes,
	}, nil
}

/*
PresignUpload returns a presigned POST the browser uploads to directly.

The size is signed into the request, so the storage service itself refuses a
body of any other length — that is the only bound that applies before the bytes
land. It is a PUT rather than a POST because Backblaze B2's S3-compatible API
lists browser uploads to a presigned POST as unsupported, and a presigned PUT
has no policy document that could carry a size range instead.

A client that lies small gets a failed upload; one that lies large is caught by
the size check on the object that actually landed.

A checksum is signed the same way, as a header the client has to replay, so the
storage service refuses a body with any other SHA-256 and stores nothing. It only
holds because an upload is one PUT: a multipart upload has no whole-body checksum.

Args:

	ctx (context.Context): Context for the presign call
	objectKey (string): Destination key, events/<event_id>/<photo_id>.<ext>
	contentLength (int64): Exact number of bytes the upload will carry
	checksumSHA256 (string): Standard base64 of the body's SHA-256; empty for none

Returns:

	*PresignedUpload: URL, method and the headers the client must send
	error: Presign failure
*/
func (s *Store) PresignUpload(ctx context.Context, bucket, objectKey string, contentLength int64, checksumSHA256 string) (*interfaces.PresignedUpload, error) {
	if objectKey == "" {
		return nil, errors.New("presign upload: object key is required")
	}
	if contentLength <= 0 {
		return nil, errors.New("presign upload: content length must be positive")
	}
	if s.maxUploadBytes > 0 && contentLength > s.maxUploadBytes {
		return nil, fmt.Errorf("presign upload: %d bytes exceeds the %d byte limit", contentLength, s.maxUploadBytes)
	}

	input := &s3.PutObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(objectKey),
		// Set so the presigner signs it: the storage service then rejects any
		// body whose length differs, which is what bounds an upload before it
		// lands rather than after.
		ContentLength: aws.Int64(contentLength),
	}
	if checksumSHA256 != "" {
		// The round trip refuses every other spelling of a digest, as the service's
		// own check does: the decoder alone skips newlines.
		digest, err := base64.StdEncoding.Strict().DecodeString(checksumSHA256)
		if err != nil || len(digest) != sha256.Size || base64.StdEncoding.EncodeToString(digest) != checksumSHA256 {
			return nil, errors.New("presign upload: checksum must be the standard base64 of a SHA-256 digest")
		}
		input.ChecksumSHA256 = aws.String(checksumSHA256)
	}

	presigned, err := s.presign.PresignPutObject(ctx, input, func(o *s3.PresignOptions) {
		o.Expires = s.uploadURLTTL
	})
	if err != nil {
		return nil, fmt.Errorf("presign upload %q: %w", objectKey, err)
	}

	// Every signed header has to be replayed by the client, so they are handed
	// over explicitly rather than left for the client to guess.
	headers := map[string]string{"Content-Length": strconv.FormatInt(contentLength, 10)}
	for name, values := range presigned.SignedHeader {
		if len(values) > 0 {
			headers[name] = values[0]
		}
	}

	return &interfaces.PresignedUpload{
		URL:     presigned.URL,
		Method:  presigned.Method,
		Headers: headers,
	}, nil
}

/*
PresignDownload returns a short-lived GET URL for a private object.

Args:

	ctx (context.Context): Context for the presign call
	objectKey (string): Key of the object to read
	ttl (time.Duration): Lifetime of the URL; <= 0 means the configured default

Returns:

	string: Signed URL, a secret that must not be logged
	error: Presign failure
*/
func (s *Store) PresignDownload(ctx context.Context, bucket, objectKey string, ttl time.Duration) (string, error) {
	if objectKey == "" {
		return "", errors.New("presign download: object key is required")
	}
	if ttl <= 0 {
		ttl = s.uploadURLTTL
	}

	presigned, err := s.presign.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(objectKey),
	}, func(o *s3.PresignOptions) {
		o.Expires = ttl
	})
	if err != nil {
		return "", wrapError("presign download", objectKey, err)
	}

	return presigned.URL, nil
}

/*
Stat returns the object's size in bytes without reading it.

Args:

	ctx (context.Context): Context for the request
	objectKey (string): Key of the object to describe

Returns:

	int64: Size in bytes
	error: ErrObjectNotFound if the object is gone, otherwise the request error
*/
func (s *Store) Stat(ctx context.Context, bucket, objectKey string) (int64, error) {
	if objectKey == "" {
		return 0, errors.New("stat: object key is required")
	}

	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(objectKey),
	})
	if err != nil {
		return 0, wrapError("stat", objectKey, err)
	}
	if out.ContentLength == nil {
		return 0, fmt.Errorf("stat %q: response carried no content length", objectKey)
	}

	return *out.ContentLength, nil
}

/*
ReadPrefix returns at most n leading bytes of the object. It is how the
format check reads a signature without paying for the whole photo.

Args:

	ctx (context.Context): Context for the request
	objectKey (string): Key of the object to read
	n (int): Maximum number of leading bytes to return

Returns:

	[]byte: Up to n bytes; fewer if the object is shorter
	error: ErrObjectNotFound if the object is gone, otherwise the request error
*/
func (s *Store) ReadPrefix(ctx context.Context, bucket, objectKey string, n int) ([]byte, error) {
	if objectKey == "" {
		return nil, errors.New("read prefix: object key is required")
	}
	if n <= 0 {
		return nil, errors.New("read prefix: n must be positive")
	}

	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(objectKey),
		Range:  aws.String(fmt.Sprintf("bytes=0-%d", n-1)),
	})
	if err != nil {
		return nil, wrapError("read prefix", objectKey, err)
	}
	defer func() { _ = out.Body.Close() }()

	// A store that ignores Range would otherwise stream the whole photo; the
	// limit keeps a misbehaving endpoint from turning a sniff into a download.
	prefix, err := io.ReadAll(io.LimitReader(out.Body, int64(n)))
	if err != nil {
		return nil, wrapError("read prefix", objectKey, err)
	}

	return prefix, nil
}

/*
SHA256 returns the standard base64 SHA-256 of the whole object. The body is
streamed through the hash, never held in memory, so a photo at the size limit
costs a download and not an allocation.

Args:

	ctx (context.Context): Context for the request; it bounds the whole download
	bucket (string): Bucket holding the object
	objectKey (string): Key of the object to hash

Returns:

	string: Base64 of the 32 byte digest
	error: ErrObjectNotFound if the object is gone, otherwise the request error
*/
func (s *Store) SHA256(ctx context.Context, bucket, objectKey string) (string, error) {
	if objectKey == "" {
		return "", errors.New("sha256: object key is required")
	}

	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(objectKey),
	})
	if err != nil {
		return "", wrapError("sha256", objectKey, err)
	}
	defer func() { _ = out.Body.Close() }()

	hash := sha256.New()
	// A body cut short is an error from Copy, which must not be mistaken for the
	// digest of a shorter object.
	if _, err := io.Copy(hash, out.Body); err != nil {
		return "", wrapError("sha256", objectKey, err)
	}

	return base64.StdEncoding.EncodeToString(hash.Sum(nil)), nil
}

/*
Delete removes the object.

Args:

	ctx (context.Context): Context for the request
	objectKey (string): Key of the object to remove

Returns:

	error: ErrObjectNotFound if the object is gone, otherwise the request error
*/
func (s *Store) Delete(ctx context.Context, bucket, objectKey string) error {
	if bucket == "" || objectKey == "" {
		return errors.New("delete: bucket and object key are required")
	}

	if _, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(objectKey),
	}); err != nil {
		return wrapError("delete", objectKey, err)
	}

	return nil
}

// wrapError annotates an SDK error with the operation and key, and maps a
// missing object onto ErrObjectNotFound so callers can tell 404 from a real
// failure without importing the SDK.
// DeleteMany removes up to deleteBatch keys per request.
//
// The SDK's batch call is what the event cleanup needs: one request per thousand
// objects rather than one per object, so deleting a five-hundred-photo event is
// not five hundred sequential round trips held inside one request. A key the
// store does not have is not a failure — the call is a no-op for it, which is
// what makes a retried cleanup safe.
func (s *Store) DeleteMany(ctx context.Context, bucket string, objectKeys []string) error {
	if bucket == "" {
		return errors.New("delete many: bucket is required")
	}

	for start := 0; start < len(objectKeys); start += deleteBatch {
		end := min(start+deleteBatch, len(objectKeys))

		identifiers := make([]types.ObjectIdentifier, 0, end-start)
		for _, key := range objectKeys[start:end] {
			identifiers = append(identifiers, types.ObjectIdentifier{Key: aws.String(key)})
		}

		out, err := s.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(bucket),
			Delete: &types.Delete{Objects: identifiers, Quiet: aws.Bool(true)},
		})
		if err != nil {
			return wrapError("delete many", bucket, err)
		}
		// A batch call answers 200 with a per-key error list, so a partial
		// failure is not visible in the status.
		if len(out.Errors) > 0 {
			return fmt.Errorf("delete many in %q: %d of %d keys failed, first: %s",
				bucket, len(out.Errors), len(identifiers), aws.ToString(out.Errors[0].Message))
		}
	}

	return nil
}

// deleteBatch is S3's own ceiling on one delete request.
const deleteBatch = 1000

func wrapError(op, objectKey string, err error) error {
	if isNotFound(err) {
		return fmt.Errorf("%s %q: %w", op, objectKey, ErrObjectNotFound)
	}
	return fmt.Errorf("%s %q: %w", op, objectKey, err)
}

// isNotFound recognises both a modelled error code and a bare 404, because
// HeadObject (a HEAD request) carries no body for the SDK to parse a code from.
func isNotFound(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound", "404":
			return true
		}
	}

	var responseErr *awshttp.ResponseError
	return errors.As(err, &responseErr) && responseErr.HTTPStatusCode() == http.StatusNotFound
}
