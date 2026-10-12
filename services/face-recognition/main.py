import logging
from collections.abc import AsyncGenerator
from contextlib import asynccontextmanager

from fastapi import FastAPI, Response

from api.routes.faces import router as faces_router
from api.routes.health import router as health_router
from auth.jwks import JWKSProvider
from auth.middleware import AuthMiddleware
from config import config
from database.session import create_engine, create_session_factory
from indexer.inference import InferenceEngine
from observability import METRICS_CONTENT_TYPE, install_logging, render_metrics


@asynccontextmanager
async def lifespan(app: FastAPI) -> AsyncGenerator[None]:
    """Build the process's singletons onto ``app.state`` and start the model.

    Every one of them is read back off ``app.state`` — by the middleware and by
    the providers in ``api/deps.py`` — rather than imported as a module global,
    so a test substitutes a value by setting it on its own app instead of
    patching another module's state.

    Two of the connections here are deliberate about timing. Creating the async
    engine opens none: the database may legitimately be unreachable while the
    service starts, and a request that needs it will fail then. Loading the face
    model is the opposite — it happens now, so a broken dlib install stops the
    process at startup rather than the user's first registration.

    Object storage is not built here at all. The API never fetches an object:
    the upload arrives on the request, and the bucket is read by the worker
    alone, which builds its own adapter. An ``app.state.storage`` was built here
    for a provider that never appeared, and nothing in this process ever read it.
    """
    # Again here, because the import-time call is not the only order: a host
    # process that imported this module and then called `uvicorn.run` had
    # uvicorn's own log config applied *after* that call. See the helper.
    _install_service_logging()
    app.state.config = config
    app.state.engine = create_engine(config.postgres_dsn.unicode_string())
    app.state.session_factory = create_session_factory(app.state.engine)
    face_engine = InferenceEngine(
        detection_model=config.face_detection_model, num_jitters=config.num_jitters
    )
    face_engine.initialize()
    app.state.face_engine = face_engine
    app.state.jwks = JWKSProvider(str(config.jwks_url))

    yield

    await app.state.jwks.aclose()
    await app.state.engine.dispose()


# This process's records, in the format the service writes — JSON, with the job
# a record is about stamped on it. Installed as this module is imported rather
# than in the lifespan, so that a failure *during* startup is structured too.
# `worker.py` installs the same one. uvicorn's own lines do *not* keep uvicorn's
# format — that is what the helper below is for, and it is the record that
# matters most: the traceback of a 500 this service could not type.
def _install_service_logging() -> None:
    """Install this process's handler, and give uvicorn's own loggers it too.

    The record factory and the JSON line are ``observability``'s; what this adds
    is the adoption. uvicorn installs ``LOGGING_CONFIG`` when it builds its
    ``Config``, and that config gives the ``uvicorn`` and ``uvicorn.access``
    loggers ``propagate: False`` and handlers of their own. Installing a handler
    on the *root* logger — which is what
    :func:`~observability.install_logging` does — therefore does not reach them,
    and a record written by ``uvicorn.error`` never met the service's formatter.
    The one that matters is "Exception in ASGI application", the traceback
    uvicorn prints for every failure this service cannot type: it was rendered in
    uvicorn's plain-text format, whole and unbounded, which is exactly the sink
    ``observability`` documents as closed — an exception is named by its type
    rather than printed, because an exception's own text is where a credential,
    a host name or a signed URL lives.

    Called at import and again as the lifespan starts, because both orders exist.
    ``uvicorn main:app`` — the image's own ``CMD`` — builds its ``Config`` first
    and imports the application second, so the import-time call is enough and is
    the one that also covers a failure *before* the lifespan runs; a host process
    that imports this module and only then calls ``uvicorn.run`` has
    ``LOGGING_CONFIG`` applied in between, and the lifespan call is what puts the
    handler back. Both calls are idempotent — ``install_logging`` returns the one
    handler it installed, and the handler list is replaced rather than appended
    to, so a record is never written twice — and ``propagate`` stays off at every
    level, because the root logger holds the same handler and a propagating
    record would be formatted and written a second time.

    Nothing is held on this module. The handler is reachable where the process
    actually keeps it, on the root logger, which is what a test asserts against:
    a name here that held it could outlive the installation it named, and the
    tests that read it were then asserting on a variable rather than on whether
    the process installs anything at all.
    """
    handler = install_logging(config.log_level)
    for name in ("uvicorn", "uvicorn.error", "uvicorn.access"):
        uvicorn_logger = logging.getLogger(name)
        uvicorn_logger.handlers = [handler]
        uvicorn_logger.propagate = False


_install_service_logging()

app = FastAPI(
    title="Face Recognition Service",
    description="Microservice for extracting and indexing face embeddings",
    version="0.1.0",
    lifespan=lifespan,
)

app.add_middleware(AuthMiddleware)
app.include_router(faces_router)
app.include_router(health_router)


@app.get(
    "/metrics",
    summary="Prometheus metrics",
    description="Every metric this process exposes, in Prometheus's text format. "
    "Unauthenticated, like the probes: a scraper holds no token, and what is rendered "
    "is aggregate counters whose only label is a failure category drawn from a closed "
    "vocabulary — no user id, no object key, no message body.",
    responses={
        200: {
            "description": "The exposition. The queue consumer's own counters are carried by "
            "the process that runs one — a process without a consumer omits those series "
            "rather than reporting a zero that never moves. The pipeline's counters are "
            "process-wide, so they read zero where no job runs."
        }
    },
)
async def metrics() -> Response:
    """The exposition, read from the registry at the moment of the scrape.

    Nothing is cached and nothing is built here: every metric is read from the
    collectors it was registered with, so a scrape cannot report a value older
    than itself — which matters most for the counters a consumer keeps, since
    those are read off the live dataclass rather than copied into a metric of
    their own. The media type is the client's own and carries the format's
    version, the one thing a scraper parses before the body.
    """
    return Response(content=render_metrics(), media_type=METRICS_CONTENT_TYPE)
