package main

import (
	"log"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func main() {
	cfg := loadConfig("config.json")

	db, err := gorm.Open(postgres.Open(cfg.DSN()), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Warn),
	})
	if err != nil {
		log.Fatalf("db connect: %v", err)
	}

	var intakes []Intake
	if err := db.Find(&intakes).Error; err != nil {
		log.Fatalf("load intakes: %v", err)
	}
	log.Printf("loaded %d intake(s)", len(intakes))

	startReceiver(db, intakes)
}
