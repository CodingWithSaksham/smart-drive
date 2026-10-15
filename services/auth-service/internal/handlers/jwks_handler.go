package handlers

import (
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/utils"

	"github.com/gofiber/fiber/v3"
)

// JWKSProvider is the minimal interface the JWKS handler depends on.
type JWKSProvider interface {
	GetJWKS() (*service.JWKS, error)
}

type JWKSHandler struct {
	jwtService JWKSProvider
}

/*
NewJWKSHandler wires the JWKS handler to a JWKSProvider.

Args:

	jwtService (JWKSProvider): Any type that can return a JWKS.

Returns:

	*JWKSHandler: Ready-to-use JWKS handler.
*/
func NewJWKSHandler(jwtService JWKSProvider) *JWKSHandler {
	return &JWKSHandler{jwtService: jwtService}
}

/*
GetJWKS serves the public RSA key set used to verify JWT signatures, on both the
standard discovery path and its alias.

GET /.well-known/jwks.json
GET /jwks

Returns:

	200: JWKS payload with the active public key.
	500: Key serialisation failure.
*/
func (h *JWKSHandler) GetJWKS(c fiber.Ctx) error {
	jwks, err := h.jwtService.GetJWKS()
	if err != nil {
		return utils.InternalError(c, "Failed to generate JWKS")
	}
	return utils.SuccessResponse(c, fiber.StatusOK, jwks)
}
