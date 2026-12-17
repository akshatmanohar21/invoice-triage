package seed

import (
	"os"
	"testing"

	"invoice-triage/internal/webhook"
)

// The demo replays scripts/events/invoice-1002.json with X-Event-Id evt-inv-1002.
// That is only a replay if it hashes the same as the body the seed ingested.
func TestDemoEventMatchesSeededInvoice(t *testing.T) {
	file, err := os.ReadFile("../../scripts/events/invoice-1002.json")
	if err != nil {
		t.Fatal(err)
	}
	var want []byte
	for _, inv := range invoices {
		if inv.number == "INV-1002" {
			want = invoiceBody(inv)
		}
	}
	if got, exp := webhook.PayloadHash(file), webhook.PayloadHash(want); got != exp {
		t.Errorf("invoice-1002.json hashes differently from the seeded event\nseeded: %s", want)
	}
}

func TestSixInvoicesSevenGRNs(t *testing.T) {
	if len(invoices) != 6 || len(grns) != 7 {
		t.Errorf("seed must have exactly 6 invoices and 7 GRNs, has %d and %d", len(invoices), len(grns))
	}
}
