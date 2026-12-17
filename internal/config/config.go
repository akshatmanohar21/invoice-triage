// Package config holds the tunables from SPEC §3 plus runtime settings.
// Every value has the spec default and can be overridden by an environment variable.
package config

import (
	"os"
	"strconv"

	"github.com/shopspring/decimal"

	"invoice-triage/internal/matching"
)

type Config struct {
	PriceTolAbs          decimal.Decimal // ignore differences of one paisa
	PriceTolPct          decimal.Decimal // and differences under 0.5%
	LateReceiptGraceDays int
	QtyTolerance         decimal.Decimal // units are exact in this demo
	Actor                string
	DatabaseURL          string
	Port                 string
}

const Actor = "analyst@demo"

func Load() Config {
	return Config{
		PriceTolAbs:          envDecimal("PRICE_TOL_ABS", "0.01"),
		PriceTolPct:          envDecimal("PRICE_TOL_PCT", "0.005"),
		LateReceiptGraceDays: envInt("LATE_RECEIPT_GRACE_DAYS", 7),
		QtyTolerance:         envDecimal("QTY_TOLERANCE", "0"),
		Actor:                Actor,
		DatabaseURL:          env("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/invoice_triage?sslmode=disable"),
		Port:                 env("PORT", "8000"),
	}
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

func envDecimal(key, def string) decimal.Decimal {
	if v, err := decimal.NewFromString(os.Getenv(key)); err == nil {
		return v
	}
	return decimal.RequireFromString(def)
}

// Matching hands the tolerances to the pure rule engine.
func (c Config) Matching() matching.Config {
	return matching.Config{
		PriceTolAbs:          c.PriceTolAbs,
		PriceTolPct:          c.PriceTolPct,
		LateReceiptGraceDays: c.LateReceiptGraceDays,
		QtyTolerance:         c.QtyTolerance,
	}
}
