from __future__ import annotations

from typing import Any

import jwt
from jwt import PyJWKClient
from jwt.exceptions import (
    ExpiredSignatureError,
    InvalidIssuerError,
    InvalidTokenError,
)

from config import config

from .exceptions import UnauthorizedException

JWKS_URL = config.jwks_url.encoded_string()
JWKS_ISSUER = config.jwks_issuer.encoded_string()

jwks_client = PyJWKClient(
    JWKS_URL,
    cache_keys=True,
)


def authorize_user(token: str) -> dict[str, Any]:
    try:
        signing_key = jwks_client.get_signing_key_from_jwt(token)

        return jwt.decode(
            token,
            signing_key,
            algorithms=["RS256"],
            issuer=JWKS_ISSUER,
        )

    except ExpiredSignatureError as exc:
        raise UnauthorizedException("Token has expired") from exc

    except InvalidIssuerError as exc:
        raise UnauthorizedException("Invalid token issuer") from exc

    except InvalidTokenError as exc:
        raise UnauthorizedException("Invalid authentication token") from exc
