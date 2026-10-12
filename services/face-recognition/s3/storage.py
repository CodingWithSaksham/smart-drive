"""Download images from S3-compatible object storage (production: Backblaze B2)."""

import asyncio
import logging
from typing import Any, ClassVar
from urllib.parse import urlparse

import aiobotocore.session
from aiobotocore.config import AioConfig
from botocore.exceptions import BotoCoreError, ClientError

from config import config

logger = logging.getLogger(__name__)

# Path-style addressing plus SigV4 is what the Backblaze B2 S3 API documents.
_S3_CLIENT_CONFIG = AioConfig(s3={"addressing_style": "path"}, signature_version="s3v4")

_DOWNLOAD_CHUNK_SIZE = 64 * 1024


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


# The codes storage answers with when an object is not there, when it will not
# let us have it, and when it is asking us to come back. Matched on their own so
# the classification does not depend on the status being present or well typed.
_NOT_FOUND_CODES = frozenset({"404", "NoSuchKey", "NotFound"})
_ACCESS_DENIED_CODES = frozenset(
    {
        "403",
        "AccessDenied",
        "AccessDeniedException",
        "AccountProblem",
        "AllAccessDisabled",
        "InvalidAccessKeyId",
        "SignatureDoesNotMatch",
        "UnauthorizedAccess",
    }
)
_TRANSIENT_CODES = frozenset(
    {
        "500",
        "502",
        "503",
        "504",
        "InternalError",
        "InternalServerError",
        "RequestTimeout",
        "RequestTimeoutException",
        "ServiceUnavailable",
        "SlowDown",
    }
)

# The only codes that may be quoted into a log record. A code is server text —
# of any shape and any length — so an unrecognised one is named and not shown,
# the same way the queue contracts treat a version that is not a version.
_KNOWN_ERROR_CODES = _NOT_FOUND_CODES | _ACCESS_DENIED_CODES | _TRANSIENT_CODES

# What a request that never completed surfaces as: aiobotocore translates the
# aiohttp and socket failures into BotoCoreError subclasses (EndpointConnectionError,
# ConnectionClosedError, ReadTimeoutError, ResponseStreamingError, SSLError) before
# they reach this module, and the builtin pair covers a reset or a timeout raised
# underneath it. The base class is wider than that list on purpose — it also holds
# failures that are not transport-shaped, ParamValidationError and
# NoCredentialsError among them — and naming it costs nothing: everything raised
# inside the request block that no earlier clause classifies lands on the same
# TransientStorageError by way of the catch-all at the end of download_image. The
# reference is parsed before that block and is typed where it is refused, so the
# catch-all never has to cover it. CancelledError is deliberately absent: it is
# not a failure, and it derives from BaseException, so nothing here catches it.
_TRANSIENT_TRANSPORT_ERRORS = (BotoCoreError, ConnectionError, TimeoutError)


def _parse_reference(storage_reference: str) -> tuple[str, str]:
    """The bucket and key a reference names, or a permanent refusal.

    A reference is caller text and may carry a credential: ``s3://KEY:SECRET@bucket/key``
    puts the pair where the bucket belongs, so nothing from the reference is
    echoed into the failure or the log record — the reason is named and the value
    is not. The bucket is taken literally, which is what makes the allow-list
    check below a statement about the name that is actually requested: there is
    no normalisation between the check and the call, so nothing a caller writes
    can be read one way here and another way there. A reference ``urlparse``
    refuses to split — an unbalanced bracket in the netloc is one — is refused
    here too, and its exception is dropped rather than chained for the same
    reason: one of its messages quotes the netloc verbatim.
    """
    if not storage_reference.startswith("s3://"):
        logger.error("Unsupported storage reference format. Only s3:// is supported.")
        raise InvalidReference("Unsupported storage reference format.")

    try:
        # Asked only so that text no URL parser can split is refused as
        # unparseable. Nothing below reads the result: the parse it would offer
        # cannot express the key (see the note on the key itself).
        urlparse(storage_reference)
    except ValueError:
        # The parser's own refusal is this module's class of failure: text that
        # will not parse now will not parse on a redelivery either, so it is
        # permanent like the shape checks. from None because the message can
        # quote what it refused — the NFKC check prints the netloc, and the
        # netloc is where a reference's userinfo lives.
        logger.error("The storage reference could not be parsed.")
        raise InvalidReference("Unparseable storage reference.") from None

    # The bucket is the text up to the first slash; the key is everything after
    # it, taken literally (like the AWS CLI), so no percent-decoding. That one
    # split is the whole rule, and it is deliberately not `parsed.path`:
    # ``urlparse`` splits a query (``?``) and a fragment (``#``) off the path
    # and strips tabs and newlines out of it, while an object key may legally
    # contain any of those — the contract that carries it refuses only a scheme.
    # A key taken from ``parsed.path`` is therefore cut at the first such
    # character and the fetch targets a *different* object than the message
    # named, silently: `events/1/photo@2x.jpg?raw` would become
    # `events/1/photo@2x.jpg`. Only the first slash separates bucket from key,
    # so a key that begins with one — `s3://bucket//nested/image.jpg` — keeps it.
    bucket, _, key = storage_reference[len("s3://") :].partition("/")

    if not bucket or not key:
        logger.error("The storage reference names no bucket, or no key.")
        raise InvalidReference("Invalid S3 URI.")

    if bucket not in config.s3_allowed_buckets:
        logger.error("Unauthorized bucket access attempt.")
        raise BucketNotAllowed("Unauthorized bucket.")

    return bucket, key


def _code_text(code: str | None) -> str:
    """The response's error code, quoted only when it is one this module knows."""
    return code if code in _KNOWN_ERROR_CODES else "<unrecognised>"


def _classify(exc: ClientError) -> StorageError:
    """The failure a service-side error means, and the polarity a consumer acts on.

    Read from the response rather than from the exception's text. ``str(ClientError)``
    interpolates the server's own message, and the message for a signing failure
    is the string that was signed — credential scope included — so the code and
    the status are the only things taken, and both are used at their own weight:
    a code this module knows decides, a status decides when the code does not.
    A refusal that is neither recognised nor a 5xx stays permanent, because the
    same request answered by the same service will be answered the same way.

    The credential codes are the exception and the reason is in
    :class:`AccessDenied`: ``403`` and the codes that mean "these credentials"
    are transient, because what has to change for them to succeed is a
    credential, not the request. The split is deliberate — an unrecognised 4xx
    says nothing about a credential, and pays a DLQ entry for the doubt.
    """
    response = exc.response if isinstance(exc.response, dict) else {}
    error = response.get("Error")
    metadata = response.get("ResponseMetadata")

    code = error.get("Code") if isinstance(error, dict) else None
    code = code if isinstance(code, str) else None
    status = metadata.get("HTTPStatusCode") if isinstance(metadata, dict) else None
    status = status if isinstance(status, int) else None

    logger.warning(
        "Object storage answered with an error (code=%s, http_status=%s)", _code_text(code), status
    )

    if code in _NOT_FOUND_CODES or status == 404:
        return ObjectNotFound("Image not found in storage.")
    if code in _ACCESS_DENIED_CODES or status == 403:
        return AccessDenied("Storage denied access to the object.")
    if code in _TRANSIENT_CODES or (status is not None and status >= 500):
        return TransientStorageError("Object storage is temporarily unavailable.")
    return StorageError("Storage refused the request.")


def _credentials() -> dict[str, str]:
    """The configured Backblaze B2 credential pair, or nothing to pass at all.

    The pair is passed to the client whole or not at all, because neither half
    alone is a credential set: an access key with no secret is what botocore
    raises ``PartialCredentialsError`` for — a ``BotoCoreError``, so a failure
    every delivery repeats — and an empty secret signs every request with
    nothing and comes back ``403``, which the service cannot tell from a revoked
    key. Both of those are what the previous asymmetry here produced: the secret
    sat behind a truthiness check and the access key did not, so
    ``B2_ACCESS_KEY_ID=""`` plus an unset secret reached the SDK as a partial
    pair, and both-empty reached it as a credential set that signs with nothing.

    ``config`` has already read an empty value as unset and refused a half-set
    pair at startup (``Config._the_b2_credential_pair_or_none_of_it``), so this
    is a translation rather than a second guard — but it is the translation the
    call site needs, and it is the one place the "both, or neither" rule is
    expressed, so a future caller of the SDK reads it here. Nothing is passed
    when the pair is unset, which is what leaves aiobotocore's own ``AWS_*``
    environment variables and credential chain in charge.
    """
    if not config.b2_access_key_id or not config.b2_secret_access_key:
        return {}
    return {
        "aws_access_key_id": config.b2_access_key_id,
        "aws_secret_access_key": config.b2_secret_access_key.get_secret_value(),
    }


class S3Storage:
    """Downloads images from S3-compatible storage. Only supports s3:// URIs."""

    def __init__(self, max_size_bytes: int) -> None:
        """``max_size_bytes`` is required, and it is the deployment's own number.

        There is deliberately no default. ``Config.max_image_size_bytes`` is the
        one place ``MAX_IMAGE_SIZE_MB`` becomes bytes, and a default here is a
        second source of truth for the same cap — the drift this service already
        fixed once, when the adapter carried a literal that no entrypoint ever
        overrode. The default made that drift invisible in the worst place: a
        caller that forgot the cap silently got 20 MiB, including a test whose
        subject was that the deployment's own setting reaches this adapter. A
        caller that forgets it now fails where the adapter is built, rather than
        at the first object it refuses.
        """
        self.max_size_bytes = max_size_bytes
        self._session = aiobotocore.session.get_session()
        # The client is opened on first use and kept for the process's life, and
        # the lock is what keeps two concurrent downloads from opening two of
        # them — see :meth:`_connected`.
        self._client_context: Any = None
        self._client: Any = None
        self._opening = asyncio.Lock()

    async def _connected(self) -> Any:
        """The one client this adapter uses, opened under a lock on first call.

        **Building a client per download was measurable waste.** The comment that
        used to stand here said caching one was impossible because aiobotocore's
        client context manager is one-shot, and that is half true: *re-entering*
        the context manager raises "cannot reuse already awaited coroutine",
        which is what the first version of this hit. *Holding one that has been
        entered* is fine and is what this does. Measured against LocalStack on
        this machine, twelve head_bucket calls cost 22.6 ms each through a fresh
        client and 6.5 ms each through a held one — 3.5x, on the stage of every
        job that runs first.

        The lock is not paranoia: a batch's jobs run under ``worker_concurrency``
        and each retrieves its photo, so two of them reach this together. Without
        it both would open a client and one would be replaced before anything
        closed it, which is a leaked connection pool rather than a second
        download. Only the opening is serialised; the calls themselves are not.
        """
        async with self._opening:
            if self._client is None:
                context = self._session.create_client(
                    "s3",
                    region_name=config.b2_region,
                    endpoint_url=str(config.b2_endpoint_url) if config.b2_endpoint_url else None,
                    # The pair, together or not at all — see `_credentials`.
                    **_credentials(),
                    config=_S3_CLIENT_CONFIG,
                )
                client = await context.__aenter__()
                # Published only once the context is genuinely entered, so what
                # :meth:`aclose` finds held is always something it can close.
                # ``ClientCreatorContext.__aexit__`` is ``await
                # self._client.__aexit__(...)``, and ``_client`` is bound when
                # the client coroutine resolves — so a context whose
                # ``create_client`` raised is one ``__aexit__`` raises
                # ``AttributeError`` from rather than closing. Holding that
                # half-built context would make :meth:`aclose` raise on the way
                # out of a worker whose first download failed, before
                # ``database.dispose`` ever ran, and the process would report it
                # as a failure it never anticipated. It is left unheld instead,
                # which is the state ``aclose`` documents: nothing was opened, so
                # there is nothing to close.
                self._client_context = context
                self._client = client
            return self._client

    async def aclose(self) -> None:
        """Close the client this adapter opened, if it opened one.

        Called by the worker after its job loop returns, beside the database's own
        ``dispose``. That is the only production builder of this adapter — the API
        never fetches an object — and it runs one loop and then exits, so the
        client's life is that loop's. Closing it rather than leaving it to the
        interpreter keeps the responsibility where the connection was opened.

        Idempotent: an adapter whose client was never opened, or one already
        closed, has nothing to do and says nothing.
        """
        context, self._client_context = self._client_context, None
        self._client = None
        if context is not None:
            await context.__aexit__(None, None, None)

    async def download_image(self, storage_reference: str) -> bytes:
        """The object's bytes, or the failure that says what to do about it.

        Raises :class:`StorageError` for a reference of the declared type (a
        ``str``) — see the family for which failures are worth another delivery.
        The reraises below use ``from None`` rather than chaining: a botocore
        error renders the request it failed, so a chained traceback is one more
        way for a credential to reach a log, and the classification is already
        the part a reader acts on.
        """
        bucket, key = _parse_reference(storage_reference)

        try:
            client = await self._connected()

            # Head first so an oversized object is rejected before transfer.
            head = await client.head_object(Bucket=bucket, Key=key)
            size = head.get("ContentLength", 0)
            if size > self.max_size_bytes:
                logger.error("Image size %s exceeds maximum %s", size, self.max_size_bytes)
                raise ObjectTooLarge(f"Image too large: {size} bytes")

            response = await client.get_object(Bucket=bucket, Key=key)
            # The body's context manager is the release, on the way out of the
            # block and on the way out of a raise from inside it, so a body is
            # never left holding its connection. It is per response, not per
            # client: the client itself outlives the call — see :meth:`_connected`.
            async with response["Body"] as stream:
                # read() returns only what the transport has buffered, so
                # loop until EOF; cap the total so a lying ContentLength
                # can't make us buffer more than max_size_bytes.
                image_bytes = bytearray()
                while chunk := await stream.read(_DOWNLOAD_CHUNK_SIZE):
                    image_bytes.extend(chunk)
                    if len(image_bytes) > self.max_size_bytes:
                        logger.error(
                            "Image stream exceeded maximum size of %s bytes during download",
                            self.max_size_bytes,
                        )
                        raise ObjectTooLarge("Image stream too large")
                return bytes(image_bytes)

        except ClientError as exc:
            raise _classify(exc) from None
        except _TRANSIENT_TRANSPORT_ERRORS as exc:
            # The type is logged and the exception is not: a botocore connection
            # error renders the endpoint URL, and a streaming one wraps whatever
            # the transport raised underneath it.
            logger.warning(
                "Object storage request failed (%s): classified as transient",
                type(exc).__name__,
            )
            raise TransientStorageError("Object storage request failed.") from None
        except StorageError:
            # Raised by the guards above, inside this block. The catch-all below
            # is for failures this module did not author, so one it did keeps the
            # polarity it was given.
            raise
        except Exception as exc:
            # A response botocore cannot parse lands here: parsing runs outside
            # aiobotocore's own error handling, so it surfaces as a plain
            # ValueError or a ResponseParserError, and neither is a BotoCoreError.
            # Transient is the stance the clause above already takes, for the same
            # reason: a permanent mark would discard the photo silently, while a
            # retry that cannot succeed ends up in the DLQ where someone can see
            # it. The type name is logged and the exception is not — a parse
            # failure's text is response content of any shape. Cancellation is
            # untouched: CancelledError derives from BaseException, not Exception.
            logger.warning(
                "Object storage request failed (%s): classified as transient",
                type(exc).__name__,
            )
            raise TransientStorageError("Object storage request failed.") from None
