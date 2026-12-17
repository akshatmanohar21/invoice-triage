// Command server serves the triage screens and the ERP webhook.
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"time"

	"invoice-triage/internal/config"
	"invoice-triage/internal/db"
	"invoice-triage/internal/web"
)

func main() {
	ctx := context.Background()
	cfg := config.Load()

	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()
	if err := db.WaitForDB(ctx, pool, 30*time.Second); err != nil {
		log.Fatal(err)
	}

	schemaPath := os.Getenv("SCHEMA_PATH")
	if schemaPath == "" {
		schemaPath = "db/schema.sql"
	}
	sql, err := os.ReadFile(schemaPath)
	if err != nil {
		log.Fatal(err)
	}
	if applied, err := db.ApplySchemaIfMissing(ctx, pool, string(sql)); err != nil {
		log.Fatal(err)
	} else if applied {
		log.Print("schema applied")
	}

	srv, err := web.New(pool, cfg)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("listening on :%s", cfg.Port)
	log.Fatal(http.ListenAndServe(":"+cfg.Port, srv.Routes()))
}
