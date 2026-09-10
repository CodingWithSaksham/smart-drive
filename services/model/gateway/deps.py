"""
gateway/deps.py

FastAPI dependency providers for the shared gateway singletons. The
singletons are created once in main.startup() and stored on app.state;
these providers hand them to route handlers via Depends.

Usage:
    async def handler(..., producer: ProducerDep): ...
"""

from __future__ import annotations

from typing import Annotated

from aiokafka import AIOKafkaProducer
from fastapi import Depends, Request

from shared.store import EmbeddingStore, IndexStatusStore


def get_producer(request: Request) -> AIOKafkaProducer:
    return request.app.state.producer


def get_embedding_store(request: Request) -> EmbeddingStore:
    return request.app.state.embedding_store


def get_status_store(request: Request) -> IndexStatusStore:
    return request.app.state.status_store


ProducerDep = Annotated[AIOKafkaProducer, Depends(get_producer)]
EmbeddingStoreDep = Annotated[EmbeddingStore, Depends(get_embedding_store)]
StatusStoreDep = Annotated[IndexStatusStore, Depends(get_status_store)]
