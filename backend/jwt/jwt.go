package jwt

import (
	"fmt"
	"log"
	"os"
	"time"

	"smartdrive/database"

	"github.com/golang-jwt/jwt/v5"
)

type Claims struct {
	Email    string `json:"email"`
	Username string `json:"username"`
	jwt.RegisteredClaims
}

var jwtSecret = os.Getenv("JWT_SECRET")

func GenerateJWT(email string, username string) (string, error) {
	if jwtSecret == "" {
		log.Fatalln("JWT_SECRET not found in .env!")
	}

	claims := Claims{
		email,
		username,
		jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(1 * time.Hour)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			Issuer:    "VikasMehta",
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signedToken, err := token.SignedString(jwtSecret)
	if err != nil {
		return "", err
	}

	userToken := database.User{
		Username:  username,
		Token:     signedToken,
		CreatedAt: time.Now(),
	}

	err = database.DB.Create(&userToken).Error
	if err != nil {
		return "", err
	}

	return signedToken, nil
}

func DecodeJWT(tokenString string) (jwt.Claims, error) {
	token, err := jwt.Parse(tokenString,
		func(token *jwt.Token) (any, error) {
			if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, fmt.Errorf("unexpected signing method: %v", token.Header["algo"])
			}

			return []byte(jwtSecret), nil
		})
	if err != nil || !token.Valid {
		return nil, err
	}

	return token.Claims, nil
}
