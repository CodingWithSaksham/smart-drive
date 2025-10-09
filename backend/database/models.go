package database

import "time"

type User struct {
	ID        uint   `gorm:"primaryKey"`
	Username  string `gorm:"size:100; not null; index"`
	Token     string `gorm:"not null"`
	CreatedAt time.Time
}
