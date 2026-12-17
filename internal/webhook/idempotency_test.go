package webhook_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"invoice-triage/internal/config"
	"invoice-triage/internal/db"
	"invoice-triage/internal/seed"
	"invoice-triage/internal/webhook"
)

// These tests need the seeded Postgres from compose. They TRUNCATE and reseed it,
// so point TEST_DATABASE_URL at a demo database, never one you care about.
var testURL = os.Getenv("TEST_DATABASE_URL")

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

func reseed(ctx context.Context, pool *pgxpool.Pool) error {
	cfg := config.Load()
	cfg.DatabaseURL = testURL
	return seed.Run(ctx, pool, cfg, false, io.Discard)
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

// fresh returns a pool on a freshly seeded database, or skips the test.
func fresh(t *testing.T) (*pgxpool.Pool, *webhook.Handler) {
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
	cfg := config.Load()
	cfg.DatabaseURL = testURL
	return pool, &webhook.Handler{Pool: pool, Cfg: cfg}
}

func post(t *testing.T, h *webhook.Handler, eventID string, body []byte) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/webhooks/erp", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Event-Id", eventID)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	dec := json.NewDecoder(rec.Body)
	dec.UseNumber() // keep numbers exact, as written
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("response is not JSON: %q", rec.Body.String())
	}
	return rec.Code, out
}

func demoBody(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("../../scripts/events/invoice-1002.json")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type counts struct {
	Invoice, Exception, GRN, Processed, ActionAudit, Replayed, IgnoredKey int
}

func count(t *testing.T, pool *pgxpool.Pool) counts {
	t.Helper()
	var c counts
	err := pool.QueryRow(context.Background(), `
SELECT (SELECT count(*) FROM invoice),
       (SELECT count(*) FROM exception),
       (SELECT count(*) FROM goods_receipt),
       (SELECT count(*) FROM processed_event),
       (SELECT count(*) FROM audit_event WHERE action LIKE 'action.%'),
       (SELECT count(*) FROM audit_event WHERE action = 'webhook.replayed_ignored'),
       (SELECT count(*) FROM audit_event WHERE action = 'webhook.ignored_duplicate_business_key')`).
		Scan(&c.Invoice, &c.Exception, &c.GRN, &c.Processed, &c.ActionAudit, &c.Replayed, &c.IgnoredKey)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestReplayIsIgnored(t *testing.T) {
	pool, h := fresh(t)
	before := count(t, pool)

	code, out := post(t, h, "evt-inv-1002", demoBody(t))
	if code != 200 || out["status"] != "duplicate" || out["actions_taken"] != json.Number("0") {
		t.Fatalf("got %d %v", code, out)
	}
	after := count(t, pool)
	if after.Replayed != before.Replayed+1 {
		t.Errorf("want exactly one new webhook.replayed_ignored row, got %d -> %d", before.Replayed, after.Replayed)
	}
	// Everything else is untouched.
	after.Replayed = before.Replayed
	if after != before {
		t.Errorf("replay changed state:\n before %+v\n after  %+v", before, after)
	}
}

func TestSameEventIdDifferentPayloadIs409(t *testing.T) {
	pool, h := fresh(t)
	before := count(t, pool)

	mutated := []byte(strings.Replace(string(demoBody(t)), "3420.00", "3421.00", 1))
	code, out := post(t, h, "evt-inv-1002", mutated)
	if code != 409 || out["error"] != "event_id_reused_with_different_payload" {
		t.Fatalf("got %d %v", code, out)
	}
	if after := count(t, pool); after != before {
		t.Errorf("409 changed state:\n before %+v\n after  %+v", before, after)
	}
}

func TestSameInvoiceNumberFreshEventIdIsDuplicateBusinessKey(t *testing.T) {
	pool, h := fresh(t)
	before := count(t, pool)

	code, out := post(t, h, "evt-brand-new", demoBody(t))
	if code != 200 || out["status"] != "duplicate_business_key" || out["actions_taken"] != json.Number("0") {
		t.Fatalf("got %d %v", code, out)
	}
	after := count(t, pool)
	if after.IgnoredKey != before.IgnoredKey+1 {
		t.Errorf("want one webhook.ignored_duplicate_business_key row, got %d -> %d", before.IgnoredKey, after.IgnoredKey)
	}
	after.IgnoredKey = before.IgnoredKey
	if after != before {
		t.Errorf("nothing should be inserted:\n before %+v\n after  %+v", before, after)
	}
}

func TestValidationNamesTheField(t *testing.T) {
	_, h := fresh(t)
	base := string(demoBody(t))
	cases := []struct{ name, from, to, field string }{
		{"bad po_line_no", `"po_line_no": 1`, `"po_line_no": 9`, "lines[0].po_line_no"},
		{"unknown PO", `PO-1042`, `PO-9999`, "po_number"},
		{"unknown supplier", `KAVERI`, `NOBODY`, "supplier_code"},
		{"wrong subtotal", `19000.00`, `19500.00`, "subtotal"},
		{"wrong total", `22420.00`, `22000.00`, "total"},
	}
	for i, c := range cases {
		body := strings.Replace(base, "INV-1002", "INV-9"+string(rune('0'+i)), 1)
		body = strings.Replace(body, c.from, c.to, 1)
		code, out := post(t, h, "evt-bad-"+string(rune('0'+i)), []byte(body))
		if code != 422 || out["field"] != c.field || out["actions_taken"] != json.Number("0") {
			t.Errorf("%s: got %d %v, want 422 naming %s", c.name, code, out, c.field)
		}
	}
}
