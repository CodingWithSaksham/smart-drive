package routes

import (
	routes "smartdrive/routes/authentication"

	"github.com/gin-gonic/gin"
)

func AuthGroup(group *gin.RouterGroup) {
	group.GET("/login/", routes.UserLogin)
	group.POST("/auth/", routes.UserAuth)
}
