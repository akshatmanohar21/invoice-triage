package actions_test

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"invoice-triage/internal/actions"
	"invoice-triage/internal/config"
	"invoice-triage/internal/db"
	"invoice-triage/internal/seed"
)

// These tests need the seeded Postgres from compose. They TRUNCATE and reseed it,
// so point TEST_DATABASE_URL at a demo database, never one you care about.
var testURL = os.Getenv("TEST_DATABASE_URL")

func testConfig() config.Config {
	cfg := config.Load()
	cfg.DatabaseURL = testURL
	return cfg
}

func reseed(ctx context.Context, pool *pgxpool.Pool) error {
	return seed.Run(ctx, pool, testConfig(), false, io.Discard)
}

// Both test packages truncate and reseed the same database, and `go test ./...`
// runs packages in parallel. A session advisory lock makes each test own the
// database from reseed until cleanup.
const testLockKey = 730145

func lockAndReseed(ctx context.Context, pool *pgxpool.Pool) (release func(), err error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, testLockKey); err != nil {
		conn.Release()
		return nil, err
	}
	release = func() {
		_, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, testLockKey)
		conn.Release()
	}
	if err := reseed(ctx, pool); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func TestMain(m *testing.M) {
	if testURL != "" {
		ctx := context.Background()
		pool, err := db.Connect(ctx, testURL)
		if err == nil {
			var release func()
			if release, err = lockAndReseed(ctx, pool); err == nil {
				release()
			}
			pool.Close()
		}
		if err != nil {
			println("TestMain: cannot reseed:", err.Error())
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

func fresh(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database tests")
	}
	ctx := context.Background()
	pool, err := db.Connect(ctx, testURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	release, err := lockAndReseed(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release) // runs before pool.Close: cleanups are last in, first out
	return pool
}

func invoiceID(t *testing.T, pool *pgxpool.Pool, number string) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(context.Background(), `SELECT id FROM invoice WHERE invoice_number = $1`, number).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func actionAudit(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT action FROM audit_event WHERE action LIKE 'action.%' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

func str(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) string {
	t.Helper()
	var s string
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEveryActionWritesExactlyOneAuditRow(t *testing.T) {
	pool := fresh(t)
	ctx := context.Background()
	cases := []struct{ invoice, reason, audit string }{
		{"INV-1002", "DUPLICATE_RECEIPT", "action.void_duplicate_grn"},
		{"INV-1003", "LATE_RECEIPT", "action.reset_due_date"},
		{"INV-1004", "PARTIAL_RECEIPT", "action.part_approve"},
		{"INV-1005", "PRICE_MISMATCH", "action.dispute_price"},
	}
	for i, c := range cases {
		if err := actions.Run(ctx, pool, testConfig(), invoiceID(t, pool, c.invoice), c.reason); err != nil {
			t.Fatalf("%s: %v", c.invoice, err)
		}
		got := actionAudit(t, pool)
		if len(got) != i+1 || got[i] != c.audit {
			t.Errorf("after %s want %d action rows ending %s, got %v", c.invoice, i+1, c.audit, got)
		}
	}
}

func TestActionOutcomes(t *testing.T) {
	pool := fresh(t)
	ctx := context.Background()
	for _, c := range [][2]string{
		{"INV-1002", "DUPLICATE_RECEIPT"}, {"INV-1003", "LATE_RECEIPT"},
		{"INV-1004", "PARTIAL_RECEIPT"}, {"INV-1005", "PRICE_MISMATCH"},
	} {
		if err := actions.Run(ctx, pool, testConfig(), invoiceID(t, pool, c[0]), c[1]); err != nil {
			t.Fatalf("%s: %v", c[0], err)
		}
	}
	check := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: got %q, want %q", what, got, want)
		}
	}
	// INV-1002: duplicate voided, re-matched, exception closed, at least three audit rows.
	check("INV-1002 status", str(t, pool, `SELECT status FROM invoice WHERE invoice_number='INV-1002'`), "matched")
	check("GRN-1042", str(t, pool, `SELECT status FROM goods_receipt WHERE grn_number='GRN-1042'`), "void")
	check("GRN-1039", str(t, pool, `SELECT status FROM goods_receipt WHERE grn_number='GRN-1039'`), "posted")
	check("INV-1002 open exceptions", str(t, pool, `SELECT count(*)::text FROM exception e JOIN invoice i ON i.id=e.invoice_id WHERE i.invoice_number='INV-1002' AND e.status='open'`), "0")
	var trail int
	if err := pool.QueryRow(ctx, `
SELECT count(*) FROM audit_event
WHERE (entity_type = 'invoice' AND entity_id = $1)
   OR (entity_type = 'goods_receipt' AND entity_id = (SELECT id FROM goods_receipt WHERE grn_number = 'GRN-1042'))`,
		invoiceID(t, pool, "INV-1002")).Scan(&trail); err != nil {
		t.Fatal(err)
	}
	if trail < 3 {
		t.Errorf("INV-1002 should have at least 3 audit rows, got %d", trail)
	}
	// INV-1003
	check("INV-1003 due", str(t, pool, `SELECT due_date::text FROM invoice WHERE invoice_number='INV-1003'`), "2027-01-11")
	check("INV-1003 approved", str(t, pool, `SELECT approved_amount::text FROM invoice WHERE invoice_number='INV-1003'`), "101480.00")
	check("INV-1003 status", str(t, pool, `SELECT status FROM invoice WHERE invoice_number='INV-1003'`), "resolved")
	// INV-1004: 480 x 85 = 40,800 + 18% = 48,144.00; backorder 720
	check("INV-1004 approved", str(t, pool, `SELECT approved_amount::text FROM invoice WHERE invoice_number='INV-1004'`), "48144.00")
	check("INV-1004 backorder", str(t, pool, `SELECT qty_open::text FROM backorder b JOIN invoice i ON i.id=b.invoice_id WHERE i.invoice_number='INV-1004'`), "720.000")
	// INV-1005: disputed, nothing approved
	check("INV-1005 status", str(t, pool, `SELECT status FROM invoice WHERE invoice_number='INV-1005'`), "disputed")
	check("INV-1005 dispute", str(t, pool, `SELECT dispute_amount::text FROM invoice WHERE invoice_number='INV-1005'`), "15000.00")
	check("INV-1005 approved", str(t, pool, `SELECT COALESCE(approved_amount::text, 'none') FROM invoice WHERE invoice_number='INV-1005'`), "none")
}

func TestWrongReasonCodeIs422AndChangesNothing(t *testing.T) {
	pool := fresh(t)
	id := invoiceID(t, pool, "INV-1005") // PRICE_MISMATCH, allowed action DISPUTE_PRICE
	err := actions.Run(context.Background(), pool, testConfig(), id, "PARTIAL_RECEIPT")
	var ae *actions.Error
	if !errors.As(err, &ae) || ae.Status != 422 {
		t.Fatalf("want 422, got %v", err)
	}
	if !strings.Contains(ae.Message, "DISPUTE_PRICE") {
		t.Errorf("message should name the allowed action: %q", ae.Message)
	}
	if got := actionAudit(t, pool); len(got) != 0 {
		t.Errorf("a rejected action wrote audit rows: %v", got)
	}
	if s := str(t, pool, `SELECT status FROM invoice WHERE id=$1`, id); s != "blocked" {
		t.Errorf("invoice should stay blocked, is %s", s)
	}
}

func TestResolvedExceptionIs409(t *testing.T) {
	pool := fresh(t)
	ctx := context.Background()
	id := invoiceID(t, pool, "INV-1005")
	if err := actions.Run(ctx, pool, testConfig(), id, "PRICE_MISMATCH"); err != nil {
		t.Fatal(err)
	}
	// Same code again, and a wrong code: both are 409, the exception is already resolved.
	for _, code := range []string{"PRICE_MISMATCH", "PARTIAL_RECEIPT"} {
		err := actions.Run(ctx, pool, testConfig(), id, code)
		var ae *actions.Error
		if !errors.As(err, &ae) || ae.Status != 409 {
			t.Errorf("code %s: want 409, got %v", code, err)
		}
	}
	if got := actionAudit(t, pool); len(got) != 1 {
		t.Errorf("want exactly one action row, got %v", got)
	}
}
