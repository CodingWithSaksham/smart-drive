package main

import (
	"log"

	_ "smartdrive/database"
	"smartdrive/middleware"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"
)

var (
	debug          bool = true
	frontendURL    string
	allowedOrigin  []string
	allowedMethods []string = []string{"GET", "POST"}
	allowedHeaders []string = []string{"Origin", "Content-Type", "Accept"}
	exposeHeaders  []string = []string{"Content-Length"}

	router *gin.Engine = gin.Default()
)

func init() {
	if debug {
		frontendURL = "http://localhost:8000"
	} else {
		frontendURL = "https://smartdrive.ccstiet.com"
	}

	allowedOrigin = []string{
		"http://localhost:3000",
		"http://localhost:8000",
		frontendURL,
	}
}

func main() {
	if err := godotenv.Load(); err != nil {
		log.Println("No .env found, using DEFAULTS")
	}

	if !debug {
		router.Use(cors.New(cors.Config{
			AllowOrigins:  allowedOrigin,
			AllowHeaders:  allowedHeaders,
			AllowMethods:  allowedMethods,
			ExposeHeaders: exposeHeaders,
		}))
	}

	router.Use(middleware.JWTMiddleware())

	router.Run()
}
