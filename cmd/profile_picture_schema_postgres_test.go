package main

import (
	"os"
	"testing"

	"arker/internal/models"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestPostgresProfilePictureMigrationOnLegacyTable(t *testing.T) {
	dsn := os.Getenv("ARKER_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set ARKER_TEST_POSTGRES_DSN for the PostgreSQL migration test")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer tx.Rollback()
	if err := tx.Exec(`CREATE TEMP TABLE archive_items (id bigint PRIMARY KEY, status text, deleted_at timestamptz)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := tx.Exec(`INSERT INTO archive_items (id, status) VALUES (1, 'completed')`).Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := ensureProfilePictureSchema(tx); err != nil {
			t.Fatal(err)
		}
	}
	var item models.ArchiveItem
	if err := tx.First(&item, 1).Error; err != nil {
		t.Fatal(err)
	}
	if item.Status != "completed" || item.ProfilePictureKey != "" {
		t.Fatalf("unexpected legacy item after migration: %+v", item)
	}
	if err := tx.Model(&item).UpdateColumn("profile_picture_key", "capture/profile.jpg").Error; err != nil {
		t.Fatalf("store profile picture key after migration: %v", err)
	}
}
