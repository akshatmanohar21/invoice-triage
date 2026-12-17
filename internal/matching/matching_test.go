package matching

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func date(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

var cfg = Config{
	PriceTolAbs:          d("0.01"),
	PriceTolPct:          d("0.005"),
	LateReceiptGraceDays: 7,
	QtyTolerance:         d("0"),
}

// grn builds a posted receipt of qty against PO line 1.
func grn(num, dn, on, qty string) Receipt {
	return Receipt{GRNNumber: num, DeliveryNote: dn, ReceivedAt: date(on), Status: "posted",
		Lines: []ReceiptLine{{POLineID: 1, Qty: d(qty)}}}
}

// snap is a one-line invoice on a one-line PO.
func snap(inv, po, invDate, desc, ordered, poPrice, qty, price string, terms int, rs ...Receipt) Snapshot {
	return Snapshot{
		InvoiceNumber: inv, PONumber: po, InvoiceDate: date(invDate), DueDate: date(invDate).AddDate(0, 0, terms),
		TermsDays: terms,
		Lines:     []InvoiceLine{{POLineID: 1, Qty: d(qty), UnitPrice: d(price)}},
		POLines:   []POLine{{ID: 1, LineNo: 1, Description: desc, Ordered: d(ordered), UnitPrice: d(poPrice)}},
		Receipts:  rs,
	}
}

func seedSnapshots() map[string]Snapshot {
	return map[string]Snapshot{
		"INV-1001": snap("INV-1001", "PO-1041", "2026-11-22", "MS bracket 40mm", "200", "450.00", "200", "450.00", 30,
			grn("GRN-1031", "DN-701", "2026-11-20", "200")),
		"INV-1002": snap("INV-1002", "PO-1042", "2026-12-06", "Corrugated box 5-ply", "500", "38.00", "500", "38.00", 45,
			grn("GRN-1039", "DN-771", "2026-12-02", "500"), grn("GRN-1042", "DN-771", "2026-12-05", "500")),
		"INV-1003": snap("INV-1003", "PO-1043", "2026-12-01", "Hydraulic hose 3/4in", "40", "2150.00", "40", "2150.00", 30,
			grn("GRN-1035", "DN-705", "2026-12-12", "40")),
		"INV-1004": snap("INV-1004", "PO-1044", "2026-12-09", "Steel fastener M8", "1200", "85.00", "1200", "85.00", 30,
			grn("GRN-1037", "DN-712", "2026-12-08", "480")),
		"INV-1005": snap("INV-1005", "PO-1045", "2026-12-08", "Aluminium sheet 2mm", "60", "4600.00", "60", "4850.00", 30,
			grn("GRN-1038", "DN-718", "2026-12-07", "60")),
		"INV-1006": snap("INV-1006", "PO-1046", "2026-12-10", "Safety glove pair", "25", "320.00", "25", "320.00", 45,
			grn("GRN-1040", "DN-780", "2026-12-09", "25")),
	}
}

func TestSeedScenarios(t *testing.T) {
	want := map[string]struct {
		reason   Reason
		action   string
		headline string
	}{
		"INV-1001": {},
		"INV-1002": {DuplicateReceipt, ActionVoidDuplicateGRN,
			"Invoice INV-1002 bills 500 units of Corrugated box 5-ply. GRN-1039 and GRN-1042 both record delivery note DN-771, so 1,000 units were receipted against a PO for 500."},
		"INV-1003": {LateReceipt, ActionResetDueDate,
			"Goods for PO-1043 arrived on 12 Dec 2026, 11 days after the invoice date and past the 7-day window. The payment clock should start at receipt, not at billing."},
		"INV-1004": {PartialReceipt, ActionPartApprove,
			"480 of 1,200 units of Steel fastener M8 have been receipted. 720 are still missing, and the invoice bills all 1,200."},
		"INV-1005": {PriceMismatch, ActionDisputePrice,
			"Aluminium sheet 2mm is invoiced at ₹4,850 against a PO price of ₹4,600, ₹250 a unit, ₹15,000 too much on 60 units."},
		"INV-1006": {},
	}
	for num, s := range seedSnapshots() {
		got := Evaluate(s, cfg)
		w := want[num]
		if w.reason == "" {
			if !got.Matched {
				t.Errorf("%s: want matched, got %s", num, got.Reason)
			}
			continue
		}
		if got.Matched || got.Reason != w.reason || got.NextAction != w.action {
			t.Errorf("%s: got matched=%v reason=%s action=%s, want %s/%s", num, got.Matched, got.Reason, got.NextAction, w.reason, w.action)
		}
		if got.Headline != w.headline {
			t.Errorf("%s headline:\n got  %q\n want %q", num, got.Headline, w.headline)
		}
	}
}

func TestSeedEvidence(t *testing.T) {
	s := seedSnapshots()
	dup := Evaluate(s["INV-1002"], cfg).Evidence
	if dup.Duplicate == nil || dup.Duplicate.KeepGRN != "GRN-1039" || dup.Duplicate.VoidGRN != "GRN-1042" || len(dup.GRNs) != 2 {
		t.Errorf("duplicate evidence wrong: %+v", dup)
	}
	late := Evaluate(s["INV-1003"], cfg).Evidence.Late
	if late == nil || late.GapDays != 11 || late.RecomputedDueDay != "2027-01-11" || late.DueDate != "2026-12-31" {
		t.Errorf("late evidence wrong: %+v", late)
	}
	part := Evaluate(s["INV-1004"], cfg).Evidence.Lines
	if len(part) != 1 || !part[0].Short.Equal(d("720")) || !part[0].Received.Equal(d("480")) {
		t.Errorf("partial evidence wrong: %+v", part)
	}
	price := Evaluate(s["INV-1005"], cfg).Evidence.Lines
	if len(price) != 1 || !price[0].Delta.Equal(d("250")) || !price[0].Variance.Equal(d("15000")) {
		t.Errorf("price evidence wrong: %+v", price)
	}
}

func TestExactQuantityIsNotDuplicate(t *testing.T) {
	// two GRNs share a delivery note but total received equals ordered
	s := snap("INV-X", "PO-X", "2026-12-06", "Widget", "500", "10.00", "500", "10.00", 30,
		grn("GRN-A", "DN-1", "2026-12-02", "250"), grn("GRN-B", "DN-1", "2026-12-03", "250"))
	if r := Evaluate(s, cfg); !r.Matched {
		t.Errorf("want matched, got %s", r.Reason)
	}
}

func TestDifferentDeliveryNotesNeverDuplicate(t *testing.T) {
	s := snap("INV-X", "PO-X", "2026-12-06", "Widget", "500", "10.00", "500", "10.00", 30,
		grn("GRN-A", "DN-1", "2026-12-02", "500"), grn("GRN-B", "DN-2", "2026-12-03", "500"))
	if r := Evaluate(s, cfg); r.Reason == DuplicateReceipt {
		t.Errorf("different delivery notes must not be a duplicate")
	}
}

func TestPriceTolerance(t *testing.T) {
	rs := grn("GRN-A", "DN-1", "2026-12-01", "60")
	cases := []struct {
		name, price string
		blocked     bool
	}{
		{"0.4% tolerated", "4618.40", false},
		{"exactly 0.5% tolerated", "4623.00", false},
		{"0.6% blocked", "4627.60", true},
		{"one paisa tolerated", "4600.01", false},
		{"under price by 0.6% blocked", "4572.40", true},
	}
	for _, c := range cases {
		s := snap("INV-X", "PO-X", "2026-12-02", "Aluminium sheet 2mm", "60", "4600.00", "60", c.price, 30, rs)
		r := Evaluate(s, cfg)
		if c.blocked != (r.Reason == PriceMismatch) {
			t.Errorf("%s: got matched=%v reason=%s", c.name, r.Matched, r.Reason)
		}
	}
}

func TestPriceSmallPriceLargePct(t *testing.T) {
	// 10.06 vs 10.00 is 0.06 (above one paisa) and 0.6% (above 0.5%): blocked.
	s := snap("INV-X", "PO-X", "2026-12-02", "Washer", "100", "10.00", "100", "10.06", 30, grn("GRN-A", "DN-1", "2026-12-01", "100"))
	if r := Evaluate(s, cfg); r.Reason != PriceMismatch {
		t.Errorf("want PRICE_MISMATCH, got %s", r.Reason)
	}
}

func TestZeroPOPriceDoesNotPanic(t *testing.T) {
	s := snap("INV-X", "PO-X", "2026-12-02", "Free sample", "10", "0.00", "10", "5.00", 30, grn("GRN-A", "DN-1", "2026-12-01", "10"))
	if r := Evaluate(s, cfg); r.Reason != PriceMismatch {
		t.Errorf("want PRICE_MISMATCH, got %s", r.Reason)
	}
}

func TestPartialBeatsPrice(t *testing.T) {
	s := snap("INV-X", "PO-X", "2026-12-02", "Widget", "100", "10.00", "100", "12.00", 30, grn("GRN-A", "DN-1", "2026-12-01", "40"))
	if r := Evaluate(s, cfg); r.Reason != PartialReceipt {
		t.Errorf("want PARTIAL_RECEIPT, got %s", r.Reason)
	}
}

func TestNoReceiptsIsPartial(t *testing.T) {
	s := snap("INV-X", "PO-X", "2026-12-02", "Widget", "100", "10.00", "100", "10.00", 30)
	r := Evaluate(s, cfg)
	if r.Reason != PartialReceipt {
		t.Fatalf("want PARTIAL_RECEIPT, got %s", r.Reason)
	}
	if r.Headline != "0 of 100 units of Widget have been receipted. 100 are still missing, and the invoice bills all 100." {
		t.Errorf("headline: %q", r.Headline)
	}
}

func TestLateBeatsPartial(t *testing.T) {
	s := snap("INV-X", "PO-X", "2026-12-01", "Widget", "100", "10.00", "100", "10.00", 30, grn("GRN-A", "DN-1", "2026-12-12", "40"))
	if r := Evaluate(s, cfg); r.Reason != LateReceipt {
		t.Errorf("want LATE_RECEIPT, got %s", r.Reason)
	}
}

func TestLateWindowBoundary(t *testing.T) {
	// exactly 7 days after the invoice date is inside the window
	s := snap("INV-X", "PO-X", "2026-12-01", "Widget", "10", "10.00", "10", "10.00", 30, grn("GRN-A", "DN-1", "2026-12-08", "10"))
	if r := Evaluate(s, cfg); !r.Matched {
		t.Errorf("7 days should match, got %s", r.Reason)
	}
}

func TestVoidReceiptIgnored(t *testing.T) {
	// a voided duplicate no longer counts: the invoice matches
	void := grn("GRN-1042", "DN-771", "2026-12-05", "500")
	void.Status = "void"
	s := snap("INV-1002", "PO-1042", "2026-12-06", "Corrugated box 5-ply", "500", "38.00", "500", "38.00", 45,
		grn("GRN-1039", "DN-771", "2026-12-02", "500"), void)
	if r := Evaluate(s, cfg); !r.Matched {
		t.Errorf("want matched after void, got %s", r.Reason)
	}
}
