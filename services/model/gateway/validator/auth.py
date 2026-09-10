"""Auth-related pydantic models."""

from pydantic import BaseModel


class AuthClaims(BaseModel):
    """Verified claims of an access token (subset the gateway cares about)."""

    sub: str
    email: str
    email_verified: bool
