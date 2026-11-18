"""Unit tests for ``GET /faces/me``: the lookup must not read the vector."""

from __future__ import annotations

import json
import uuid
from types import SimpleNamespace
from typing import TYPE_CHECKING, Any, cast
from unittest.mock import AsyncMock, MagicMock

import pytest

from api.routes.faces import me

if TYPE_CHECKING:
    from sqlalchemy.ext.asyncio import AsyncSession

pytestmark = pytest.mark.unit

_USER_ID = uuid.UUID("8d3f0d0e-4f6e-4a1e-9d3e-2a52f1c9d4b7")


def _session(row: Any) -> AsyncMock:
    """A session whose one executed statement finds ``row`` (or nothing)."""
    result = MagicMock()
    result.one_or_none.return_value = row
    session = AsyncMock()
    session.execute.return_value = result
    return session


async def test_me_selects_only_the_fields_the_response_needs() -> None:
    row = SimpleNamespace(
        user_id=_USER_ID, model_name="dlib", model_version="1", preprocessing_version="2"
    )
    session = _session(row)

    response = await me(_USER_ID, cast("AsyncSession", session))

    statement = session.execute.call_args.args[0]
    assert set(statement.selected_columns.keys()) == {
        "user_id",
        "model_name",
        "model_version",
        "preprocessing_version",
    }
    assert response.model_dump() == {
        "user_id": _USER_ID,
        "model_name": "dlib",
        "model_version": "1",
        "preprocessing_version": "2",
    }


async def test_me_answers_404_not_registered_without_a_row() -> None:
    response = await me(_USER_ID, cast("AsyncSession", _session(None)))

    assert response.status_code == 404
    assert json.loads(bytes(response.body))["code"] == "not_registered"
