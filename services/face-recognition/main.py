from collections.abc import AsyncGenerator
from contextlib import asynccontextmanager

from fastapi import FastAPI

from api.routes.faces import router as faces_router
from auth.jwks import JWKSProvider
from auth.middleware import AuthMiddleware
from config import config
from database.session import create_engine, create_session_factory
from indexer.inference import InferenceEngine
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
    app.state.storage = S3Storage()
    app.state.jwks = JWKSProvider(str(config.jwks_url))

    yield

    await app.state.jwks.aclose()
    await app.state.engine.dispose()


app = FastAPI(
    title="Face Recognition Service",
    description="Microservice for extracting and indexing face embeddings",
    version="0.1.0",
    lifespan=lifespan,
)

app.add_middleware(AuthMiddleware)
app.include_router(faces_router)


@app.get("/health")
async def health() -> dict[str, str]:
    return {"status": "ok"}
