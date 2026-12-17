// Command seed reloads the demo data. `--if-empty` makes it a no-op when data exists.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"invoice-triage/internal/config"
	"invoice-triage/internal/db"
	"invoice-triage/internal/seed"
)

func main() {
	ifEmpty := flag.Bool("if-empty", false, "do nothing when data already exists")
	flag.Parse()

	ctx := context.Background()
	cfg := config.Load()
	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		fail(err)
	}
	defer pool.Close()
	if err := db.WaitForDB(ctx, pool, 30*time.Second); err != nil {
		fail(err)
	}

	schemaPath := os.Getenv("SCHEMA_PATH")
	if schemaPath == "" {
		schemaPath = "db/schema.sql"
	}
	sql, err := os.ReadFile(schemaPath)
	if err != nil {
		fail(err)
	}
	if _, err := db.ApplySchemaIfMissing(ctx, pool, string(sql)); err != nil {
		fail(err)
	}

	if err := seed.Run(ctx, pool, cfg, *ifEmpty, os.Stdout); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "seed:", err)
	os.Exit(1)
}
