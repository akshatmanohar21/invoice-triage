// Package matching is the rule engine. It is pure: a Snapshot goes in, a Result
// comes out. No database, no I/O, no clock. The caller loads and persists.
package matching

import (
	"fmt"
	"sort"
	"time"

	"github.com/shopspring/decimal"

	"invoice-triage/internal/format"
)

type Reason string

const (
	DuplicateReceipt Reason = "DUPLICATE_RECEIPT"
	LateReceipt      Reason = "LATE_RECEIPT"
	PartialReceipt   Reason = "PARTIAL_RECEIPT"
	PriceMismatch    Reason = "PRICE_MISMATCH"
)

const (
	ActionVoidDuplicateGRN = "VOID_DUPLICATE_GRN"
	ActionResetDueDate     = "RESET_DUE_DATE"
	ActionPartApprove      = "PART_APPROVE"
	ActionDisputePrice     = "DISPUTE_PRICE"
)

// Config is the tolerance set (SPEC §3). The caller passes it in.
type Config struct {
	PriceTolAbs          decimal.Decimal
	PriceTolPct          decimal.Decimal
	LateReceiptGraceDays int
	QtyTolerance         decimal.Decimal
}

type Snapshot struct {
	InvoiceNumber string
	PONumber      string
	InvoiceDate   time.Time
	DueDate       time.Time
	TermsDays     int
	Lines         []InvoiceLine
	POLines       []POLine
	Receipts      []Receipt // posted and void
}

type InvoiceLine struct {
	POLineID  int64
	Qty       decimal.Decimal
	UnitPrice decimal.Decimal
}

type POLine struct {
	ID          int64
	LineNo      int
	Description string
	Ordered     decimal.Decimal
	UnitPrice   decimal.Decimal
}

type Receipt struct {
	GRNNumber    string
	DeliveryNote string
	ReceivedAt   time.Time
	Status       string // "posted" or "void"
	Lines        []ReceiptLine
}

type ReceiptLine struct {
	POLineID int64
	Qty      decimal.Decimal
}

type Result struct {
	Matched    bool
	Reason     Reason
	NextAction string
	Headline   string
	Evidence   Evidence
}

// Evidence is stored as jsonb on the exception: what was true at block time.
// Only the block for the winning reason is filled in.
type Evidence struct {
	Duplicate *DuplicateEvidence `json:"duplicate,omitempty"`
	GRNs      []GRNEvidence      `json:"grns,omitempty"`
	Late      *LateEvidence      `json:"late,omitempty"`
	Lines     []LineEvidence     `json:"lines,omitempty"`
}

type DuplicateEvidence struct {
	POLineNo     int             `json:"po_line_no"`
	Description  string          `json:"description"`
	Ordered      decimal.Decimal `json:"ordered"`
	Received     decimal.Decimal `json:"received"`
	DeliveryNote string          `json:"delivery_note"`
	KeepGRN      string          `json:"keep_grn"`
	VoidGRN      string          `json:"void_grn"`
}

type GRNEvidence struct {
	GRNNumber    string          `json:"grn_number"`
	DeliveryNote string          `json:"delivery_note"`
	ReceivedAt   string          `json:"received_at"`
	Qty          decimal.Decimal `json:"qty"`
	Status       string          `json:"status"`
}

type LateEvidence struct {
	InvoiceDate      string `json:"invoice_date"`
	ReceiptDate      string `json:"receipt_date"`
	GapDays          int    `json:"gap_days"`
	DueDate          string `json:"due_date"`
	RecomputedDueDay string `json:"recomputed_due_date"`
}

type LineEvidence struct {
	POLineNo     int             `json:"po_line_no"`
	Description  string          `json:"description"`
	Ordered      decimal.Decimal `json:"ordered"`
	Received     decimal.Decimal `json:"received"`
	Invoiced     decimal.Decimal `json:"invoiced"`
	Short        decimal.Decimal `json:"short"`
	POPrice      decimal.Decimal `json:"po_price"`
	InvoicePrice decimal.Decimal `json:"invoice_price"`
	Delta        decimal.Decimal `json:"delta"`
	Variance     decimal.Decimal `json:"variance"` // delta * invoiced, signed
}

// Evaluate runs the four checks in fixed order and returns on the first that is
// true, so precedence is visible: duplicate, late, partial, price.
func Evaluate(s Snapshot, c Config) Result {
	lines := lineFigures(s)
	posted := postedReceipts(s.Receipts)

	// 1. DUPLICATE_RECEIPT
	if f, ok := firstOverReceived(lines); ok {
		if note, keep, void, ok := sharedDeliveryNote(posted); ok {
			return duplicateResult(s, f, note, keep, void)
		}
	}

	// 2. LATE_RECEIPT
	if len(posted) > 0 {
		receiptDate := posted[len(posted)-1].ReceivedAt // sorted ascending
		if gap := daysBetween(s.InvoiceDate, receiptDate); gap > c.LateReceiptGraceDays {
			return lateResult(s, c, receiptDate, gap)
		}
	}

	// 3. PARTIAL_RECEIPT (includes nothing receipted: received = 0)
	var short []lineFigure
	for _, f := range lines {
		if f.short.GreaterThan(c.QtyTolerance) {
			short = append(short, f)
		}
	}
	if len(short) > 0 {
		return partialResult(short)
	}

	// 4. PRICE_MISMATCH: must exceed both the absolute and the percentage tolerance
	var priced []lineFigure
	for _, f := range lines {
		if f.delta.Abs().GreaterThan(c.PriceTolAbs) && pctExceeds(f, c.PriceTolPct) {
			priced = append(priced, f)
		}
	}
	if len(priced) > 0 {
		return priceResult(priced)
	}

	return Result{Matched: true}
}

// Received sums quantity received per PO line, counting posted GRNs only.
func Received(s Snapshot) map[int64]decimal.Decimal {
	received := map[int64]decimal.Decimal{}
	for _, r := range s.Receipts {
		if r.Status != "posted" {
			continue
		}
		for _, l := range r.Lines {
			received[l.POLineID] = received[l.POLineID].Add(l.Qty)
		}
	}
	return received
}

type lineFigure struct {
	po       POLine
	ordered  decimal.Decimal
	received decimal.Decimal // posted GRNs only
	invoiced decimal.Decimal
	short    decimal.Decimal
	invPrice decimal.Decimal
	delta    decimal.Decimal
}

func lineFigures(s Snapshot) []lineFigure {
	byID := map[int64]POLine{}
	for _, p := range s.POLines {
		byID[p.ID] = p
	}
	received := Received(s)
	var out []lineFigure
	for _, l := range s.Lines {
		p := byID[l.POLineID]
		rec := received[l.POLineID]
		out = append(out, lineFigure{
			po: p, ordered: p.Ordered, received: rec, invoiced: l.Qty,
			short: l.Qty.Sub(rec), invPrice: l.UnitPrice, delta: l.UnitPrice.Sub(p.UnitPrice),
		})
	}
	return out
}

// postedReceipts returns posted GRNs oldest first (ties broken by number).
func postedReceipts(all []Receipt) []Receipt {
	var out []Receipt
	for _, r := range all {
		if r.Status == "posted" {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !day(out[i].ReceivedAt).Equal(day(out[j].ReceivedAt)) {
			return day(out[i].ReceivedAt).Before(day(out[j].ReceivedAt))
		}
		return out[i].GRNNumber < out[j].GRNNumber
	})
	return out
}

func firstOverReceived(lines []lineFigure) (lineFigure, bool) {
	for _, f := range lines {
		if f.received.GreaterThan(f.ordered) {
			return f, true
		}
	}
	return lineFigure{}, false
}

// sharedDeliveryNote finds a delivery note on two or more posted GRNs. The
// earlier GRN is kept; the later one is the double receipt to void.
func sharedDeliveryNote(posted []Receipt) (note, keep, void string, ok bool) {
	byNote := map[string][]Receipt{}
	var order []string
	for _, r := range posted {
		if _, seen := byNote[r.DeliveryNote]; !seen {
			order = append(order, r.DeliveryNote)
		}
		byNote[r.DeliveryNote] = append(byNote[r.DeliveryNote], r)
	}
	for _, n := range order {
		if g := byNote[n]; len(g) >= 2 {
			return n, g[0].GRNNumber, g[len(g)-1].GRNNumber, true
		}
	}
	return "", "", "", false
}

func pctExceeds(f lineFigure, tol decimal.Decimal) bool {
	if f.po.UnitPrice.IsZero() {
		return true // no base price to take a percentage of; the absolute test already passed
	}
	return f.delta.Div(f.po.UnitPrice).Abs().GreaterThan(tol)
}

func day(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func daysBetween(from, to time.Time) int {
	return int(day(to).Sub(day(from)).Hours() / 24)
}

func iso(t time.Time) string { return t.Format("2006-01-02") }

func lineEvidence(f lineFigure) LineEvidence {
	return LineEvidence{
		POLineNo: f.po.LineNo, Description: f.po.Description,
		Ordered: f.ordered, Received: f.received, Invoiced: f.invoiced, Short: f.short,
		POPrice: f.po.UnitPrice, InvoicePrice: f.invPrice, Delta: f.delta,
		Variance: f.delta.Mul(f.invoiced),
	}
}

func duplicateResult(s Snapshot, f lineFigure, note, keep, void string) Result {
	var grns []GRNEvidence
	for _, r := range s.Receipts { // every GRN on the PO, void included
		var q decimal.Decimal
		for _, l := range r.Lines {
			if l.POLineID == f.po.ID {
				q = q.Add(l.Qty)
			}
		}
		grns = append(grns, GRNEvidence{r.GRNNumber, r.DeliveryNote, iso(r.ReceivedAt), q, r.Status})
	}
	return Result{
		Reason:     DuplicateReceipt,
		NextAction: ActionVoidDuplicateGRN,
		Headline: fmt.Sprintf("Invoice %s bills %s units of %s. %s and %s both record delivery note %s, so %s units were receipted against a PO for %s.",
			s.InvoiceNumber, format.Qty(f.invoiced), f.po.Description, keep, void, note,
			format.Qty(f.received), format.Qty(f.ordered)),
		Evidence: Evidence{
			Duplicate: &DuplicateEvidence{f.po.LineNo, f.po.Description, f.ordered, f.received, note, keep, void},
			GRNs:      grns,
		},
	}
}

func lateResult(s Snapshot, c Config, receipt time.Time, gap int) Result {
	due := day(receipt).AddDate(0, 0, s.TermsDays)
	return Result{
		Reason:     LateReceipt,
		NextAction: ActionResetDueDate,
		Headline: fmt.Sprintf("Goods for %s arrived on %s, %d days after the invoice date and past the %d-day window. The payment clock should start at receipt, not at billing.",
			s.PONumber, format.Date(receipt), gap, c.LateReceiptGraceDays),
		Evidence: Evidence{Late: &LateEvidence{iso(s.InvoiceDate), iso(receipt), gap, iso(s.DueDate), iso(due)}},
	}
}

// partialResult: the headline names the first short line; evidence lists them all.
func partialResult(short []lineFigure) Result {
	f := short[0]
	ev := Evidence{}
	for _, l := range short {
		ev.Lines = append(ev.Lines, lineEvidence(l))
	}
	return Result{
		Reason:     PartialReceipt,
		NextAction: ActionPartApprove,
		Headline: fmt.Sprintf("%s of %s units of %s have been receipted. %s are still missing, and the invoice bills all %s.",
			format.Qty(f.received), format.Qty(f.invoiced), f.po.Description,
			format.Qty(f.short), format.Qty(f.invoiced)),
		Evidence: ev,
	}
}

// priceResult: the headline names the first offending line; evidence lists them all.
func priceResult(priced []lineFigure) Result {
	f := priced[0]
	ev := Evidence{}
	for _, l := range priced {
		ev.Lines = append(ev.Lines, lineEvidence(l))
	}
	dir := "too much"
	if f.delta.IsNegative() {
		dir = "too little"
	}
	return Result{
		Reason:     PriceMismatch,
		NextAction: ActionDisputePrice,
		Headline: fmt.Sprintf("%s is invoiced at %s against a PO price of %s, %s a unit, %s %s on %s units.",
			f.po.Description, format.Rupees(f.invPrice), format.Rupees(f.po.UnitPrice),
			format.Rupees(f.delta.Abs()), format.Rupees(f.delta.Mul(f.invoiced).Abs()), dir,
			format.Qty(f.invoiced)),
		Evidence: ev,
	}
}
