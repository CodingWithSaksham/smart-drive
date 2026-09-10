"""Gateway-specific exceptions."""


class JWKSUnavailableError(RuntimeError):
    """auth-service could not be reached or returned unusable JWKS data."""


class JWKNotFoundError(RuntimeError):
    """The token's kid is not present in the JWKS even after a fresh fetch."""
