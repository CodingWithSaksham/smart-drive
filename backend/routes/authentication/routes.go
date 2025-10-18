package routes

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

func UserLogin(c *gin.Context) {
	// Assuming Aargh apni SDK time se bna le
	c.Redirect(http.StatusOK, "/auth")
}

func UserAuth(c *gin.Context) {}
