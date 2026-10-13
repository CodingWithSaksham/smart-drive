from typing import ClassVar


class StorageError(Exception):
    """Base of every failure this adapter reports.

    ``code`` is the stable, machine-readable name a consumer records, and the
    message is written here rather than assembled from anything a caller or a
    server sent — a reference can carry a credential in its userinfo and an S3
    error can quote the request it refused, so neither reaches either one. The
    risk this rules out is arbitrary content, and a value this module's own
    parser produced carries none: :class:`ObjectTooLarge` interpolates the
    integer ``ContentLength``, a number rather than text of a server's choosing.

    ``permanent`` is a class attribute and it holds for the whole family: what a
    retrieval failure means for a retry policy is fixed by the failure, not by
    the call. A missing object, a refused bucket, an object past the size guard
    and an unparseable reference will all fail exactly the same way when the
    message is delivered again, so a consumer classifies by the type it caught
    and deletes the message instead of retrying it. Two failures are worth
    another delivery and say so by overriding this: :class:`AccessDenied`, whose
    refusal is a credential an operator can supply, rotate or repair, and
    :class:`TransientStorageError`, whose request never completed.
    """

    code: ClassVar[str] = "storage_error"
    permanent: ClassVar[bool] = True


class ObjectNotFound(StorageError):  # noqa: N818 — the family is named for the failure
    """The object is not in the bucket: deleted, or never written."""

    code = "object_not_found"


class AccessDenied(StorageError):  # noqa: N818 — the family is named for the failure
    """Storage refused the request for the credentials the client carries.

    **Transient, deliberately — the polarity is the whole of the reasoning.** A
    refusal here is not a fact about the photo: the object's bytes are the same
    bytes on the next delivery, and what differs between the two is the
    credential the request was signed with, which is exactly the thing an
    operator rotates, revokes and repairs. Permanent made a minute of that work
    into a silent discard — the consumer took the terminal branch, published
    ``failed``/``access_denied`` and deleted the message, so every in-flight
    photo was gone with no redelivery and no DLQ entry to see. The other
    polarity's cost is bounded and *visible*: the message is redelivered until
    the queue's redrive limit and then waits in the DLQ, which is the same trade
    :class:`TransientStorageError` documents, and the same treatment
    ``NoCredentialsError`` — this failure without an explicit key — already had.
    What the module refuses is the polarity that hides the evidence.

    Two things that arrive under the same status code are unaffected. A bucket
    outside ``s3_allowed_buckets`` is refused before any request is made and
    stays permanent (:class:`BucketNotAllowed`) — that is a security control, not
    a credential. And an object-policy refusal genuinely will not clear: it is
    retried to the DLQ rather than dropped, which is where someone can see it.
    """

    code = "access_denied"
    permanent = False


class BucketNotAllowed(StorageError):  # noqa: N818 — the family is named for the failure
    """The reference names a bucket outside ``s3_allowed_buckets``.

    A security control rather than a convenience: the allow-list is what keeps
    a message from aiming the fetch at storage this service does not own.
    """

    code = "bucket_not_allowed"


class ObjectTooLarge(StorageError):  # noqa: N818 — the family is named for the failure
    """The object is past ``max_size_bytes``, from head_object or from the stream.

    Both halves of the guard report the same failure: the size head_object
    reports is a claim, and an object that lies about being small is the same
    refusal as one that admits it is large.
    """

    code = "object_too_large"


class InvalidReference(StorageError):  # noqa: N818 — the family is named for the failure
    """The reference is not a usable ``s3://bucket/key``."""

    code = "invalid_reference"


class TransientStorageError(StorageError):
    """The request did not complete: a 5xx, a connection reset, a timeout.

    The only retryable member of the family. The message is left on the queue
    and redelivered, and the redrive policy bounds the retries — which is why an
    unrecognised transport failure is classified here rather than dropped: a
    permanent mark would discard the photo silently, while a retry that cannot
    succeed ends up in the DLQ where someone can see it.
    """

    code = "transient_storage_error"
    permanent = False
