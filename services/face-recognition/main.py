from collections.abc import AsyncGenerator
from contextlib import asynccontextmanager

from fastapi import FastAPI

from auth.jwks import JWKSProvider
from auth.middleware import AuthMiddleware
from config import config


@asynccontextmanager
async def lifespan(app: FastAPI) -> AsyncGenerator[None]:
    """Build the JWKS provider per process; it fetches nothing until a token arrives."""
    app.state.jwks = JWKSProvider(str(config.jwks_url))
    yield
    await app.state.jwks.aclose()


app = FastAPI(
    title="Face Recognition Service",
    description="Microservice for extracting and indexing face embeddings",
    version="0.1.0",
    lifespan=lifespan,
)

# The middleware and every dependency in api/deps.py read these off the app.
app.state.config = config

app.add_middleware(AuthMiddleware)


@app.get("/health")
async def health() -> dict[str, str]:
    return {"status": "ok"}


@app.get("/protected")
async def protected() -> dict[str, str]:
    return {"message": "This is protected"}
