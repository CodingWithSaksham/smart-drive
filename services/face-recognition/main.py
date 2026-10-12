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
from s3.storage import S3Storage


@asynccontextmanager
async def lifespan(app: FastAPI) -> AsyncGenerator[None]:
    """Build the process's singletons onto ``app.state`` and start the model.

    Every one of them is read back off ``app.state`` — by the middleware and by
    the providers in ``api/deps.py`` — rather than imported as a module global,
    so a test substitutes a value by setting it on its own app instead of
    patching another module's state.

    Two of the three connections here are deliberate about timing. Creating the
    async engine opens none: the database may legitimately be unreachable while
    the service starts, and a request that needs it will fail then. Loading the
    face model is the opposite — it happens now, so a broken dlib install stops
    the process at startup rather than the user's first registration.
    """
    app.state.config = config
    app.state.engine = create_engine(config.postgres_dsn.unicode_string())
    app.state.session_factory = create_session_factory(app.state.engine)
    face_engine = InferenceEngine(
        detection_model=config.face_detection_model, num_jitters=config.num_jitters
    )
    face_engine.initialize()
    app.state.face_engine = face_engine
    app.state.storage = S3Storage(max_size_bytes=config.max_image_size_bytes)
    app.state.jwks = JWKSProvider(str(config.jwks_url))

    yield

    await app.state.jwks.aclose()
    await app.state.engine.dispose()


# This process's records, in the format the service writes — JSON, with the job
# a record is about stamped on it. Installed as this module is imported rather
# than in the lifespan, so that a failure *during* startup is structured too, and
# held here because a process's logging configuration is worth being able to see
# rather than being reachable only through the root logger. `worker.py` installs
# the same one; uvicorn's own lines keep uvicorn's format, which is its business.
LOG_HANDLER = install_logging(config.log_level)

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
