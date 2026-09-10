"""
FastAPI REST gateway — translates HTTP requests from the Go backend
into gRPC calls to the CV microservices. Route handlers live in
gateway/routes/* and get their shared singletons (Kafka producer, Redis
stores) injected via Depends from gateway/deps.py; singletons are
created here in the lifespan and stored on app.state.

The Go backend also talks directly to the gRPC query service for
streaming results in production — this gateway is for ops/management calls.
"""

from __future__ import annotations

from contextlib import asynccontextmanager
import logging
from typing import TYPE_CHECKING

from aiokafka import AIOKafkaProducer
from fastapi import Depends, FastAPI, Request
from redis.asyncio import from_url
import uvicorn

from gateway.auth import require_auth
from gateway.jwks import JWKSProvider
from gateway.routes import events, face
from shared.config import cfg
from shared.store import EmbeddingStore, IndexStatusStore

if TYPE_CHECKING:
    from collections.abc import AsyncGenerator


logging.basicConfig(level=cfg.log_level)
logger = logging.getLogger("gateway")


def _validate_auth_config() -> None:
    """JWKS is a hard dependency: refuse to boot a protected gateway without it."""
    if cfg.auth_enabled and not cfg.jwks_url:
        raise RuntimeError("AUTH_ENABLED is true but JWKS_URL is not set")


async def startup(app: FastAPI) -> None:
    _validate_auth_config()

    app.state.redis = from_url(cfg.redis_url, decode_responses=False)
    app.state.embedding_store = EmbeddingStore(app.state.redis)
    app.state.status_store = IndexStatusStore(app.state.redis)

    app.state.producer = AIOKafkaProducer(
        bootstrap_servers=cfg.kafka_brokers,
        compression_type="lz4",
        acks="all",
        enable_idempotence=True,
    )
    await app.state.producer.start()

    app.state.jwks = (
        JWKSProvider(cfg.jwks_url, ttl=cfg.jwks_cache_ttl) if cfg.auth_enabled else None
    )
    logger.info("Gateway ready")


async def shutdown(app: FastAPI) -> None:
    if app.state.producer:
        await app.state.producer.stop()
    if app.state.redis:
        await app.state.redis.close()
    if app.state.jwks:
        await app.state.jwks.aclose()


@asynccontextmanager
async def lifespan(app: FastAPI) -> AsyncGenerator:
    await startup(app)

    yield
    await shutdown(app)


app = FastAPI(
    title="SmartDrive CV Gateway",
    description="REST interface to the CV microservice cluster",
    version="1.0.0",
    lifespan=lifespan,
)

app.include_router(face.router, dependencies=[Depends(require_auth)])
app.include_router(events.router, dependencies=[Depends(require_auth)])


@app.get("/health")
async def health(request: Request) -> dict[str, str | bool]:
    try:
        await request.app.state.redis.ping()
        redis_ok = True
    except Exception:
        redis_ok = False

    return {
        "healthy": redis_ok,
        "redis": "ok" if redis_ok else "error",
        "version": "1.0.0",
    }


if __name__ == "__main__":
    uvicorn.run(
        "main:app",
        host=cfg.gateway_host,
        port=cfg.gateway_port,
        workers=cfg.worker_processes,
        loop="uvloop",
        log_level=cfg.log_level.lower(),
    )
