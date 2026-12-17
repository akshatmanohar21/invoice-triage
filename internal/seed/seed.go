// Package seed loads the six-invoice demo data of SPEC §7. Suppliers, POs and
// PO lines go in directly; GRNs and invoices go through the webhook code path,
// so their processed_event rows carry real hashes and a replay is a real replay.
package seed

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"

	"invoice-triage/internal/config"
	"invoice-triage/internal/format"
	"invoice-triage/internal/webhook"
)

type supplier struct {
	code, name string
	terms      int
}

type po struct {
	number, supplier, desc string
	qty, price             string
}

type grn struct {
	number, po, deliveryNote, date, qty string
}

type invoice struct {
	number, po, supplier, date string
	qty, price, tax            string
	expected                   string
}

var suppliers = []supplier{
	{"SUNDAR", "Sundar Metals Pvt Ltd", 30},
	{"KAVERI", "Kaveri Packaging", 45},
	{"NILA", "Nila Components", 30},
}

var pos = []po{
	{"PO-1041", "SUNDAR", "MS bracket 40mm", "200", "450.00"},
	{"PO-1042", "KAVERI", "Corrugated box 5-ply", "500", "38.00"},
	{"PO-1043", "SUNDAR", "Hydraulic hose 3/4in", "40", "2150.00"},
	{"PO-1044", "NILA", "Steel fastener M8", "1200", "85.00"},
	{"PO-1045", "SUNDAR", "Aluminium sheet 2mm", "60", "4600.00"},
	{"PO-1046", "KAVERI", "Safety glove pair", "25", "320.00"},
}

var grns = []grn{
	{"GRN-1031", "PO-1041", "DN-701", "2026-11-20", "200"},
	{"GRN-1039", "PO-1042", "DN-771", "2026-12-02", "500"},
	{"GRN-1042", "PO-1042", "DN-771", "2026-12-05", "500"},
	{"GRN-1035", "PO-1043", "DN-705", "2026-12-12", "40"},
	{"GRN-1037", "PO-1044", "DN-712", "2026-12-08", "480"},
	{"GRN-1038", "PO-1045", "DN-718", "2026-12-07", "60"},
	{"GRN-1040", "PO-1046", "DN-780", "2026-12-09", "25"},
}

const matched = "matched"

var invoices = []invoice{
	{"INV-1001", "PO-1041", "SUNDAR", "2026-11-22", "200", "450.00", "16200.00", matched},
	{"INV-1002", "PO-1042", "KAVERI", "2026-12-06", "500", "38.00", "3420.00", "DUPLICATE_RECEIPT"},
	{"INV-1003", "PO-1043", "SUNDAR", "2026-12-01", "40", "2150.00", "15480.00", "LATE_RECEIPT"},
	{"INV-1004", "PO-1044", "NILA", "2026-12-09", "1200", "85.00", "18360.00", "PARTIAL_RECEIPT"},
	{"INV-1005", "PO-1045", "SUNDAR", "2026-12-08", "60", "4850.00", "52380.00", "PRICE_MISMATCH"},
	{"INV-1006", "PO-1046", "KAVERI", "2026-12-10", "25", "320.00", "1440.00", matched},
}

// Event bodies. json.Number keeps numbers as written, unquoted.

type event struct {
	EventType  string `json:"event_type"`
	OccurredAt string `json:"occurred_at"`
	Payload    any    `json:"payload"`
}

func grnBody(g grn) []byte {
	type line struct {
		POLineNo    int         `json:"po_line_no"`
		QtyReceived json.Number `json:"qty_received"`
	}
	return mustJSON(event{"grn.posted", g.date + "T09:00:00Z", struct {
		GRNNumber    string `json:"grn_number"`
		PONumber     string `json:"po_number"`
		DeliveryNote string `json:"delivery_note_no"`
		ReceivedAt   string `json:"received_at"`
		Lines        []line `json:"lines"`
	}{g.number, g.po, g.deliveryNote, g.date, []line{{1, json.Number(g.qty)}}}})
}

func invoiceBody(inv invoice) []byte {
	type line struct {
		LineNo    int         `json:"line_no"`
		POLineNo  int         `json:"po_line_no"`
		Qty       json.Number `json:"qty"`
		UnitPrice json.Number `json:"unit_price"`
	}
	qty, price := decimal.RequireFromString(inv.qty), decimal.RequireFromString(inv.price)
	subtotal := qty.Mul(price).StringFixed(2)
	total := qty.Mul(price).Add(decimal.RequireFromString(inv.tax)).StringFixed(2)
	return mustJSON(event{"invoice.created", inv.date + "T09:00:00Z", struct {
		InvoiceNumber string      `json:"invoice_number"`
		SupplierCode  string      `json:"supplier_code"`
		PONumber      string      `json:"po_number"`
		InvoiceDate   string      `json:"invoice_date"`
		TaxAmount     json.Number `json:"tax_amount"`
		Subtotal      json.Number `json:"subtotal"`
		Total         json.Number `json:"total"`
		Lines         []line      `json:"lines"`
	}{inv.number, inv.supplier, inv.po, inv.date, json.Number(inv.tax), json.Number(subtotal), json.Number(total),
		[]line{{1, 1, json.Number(inv.qty), json.Number(inv.price)}}}})
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// eventID turns GRN-1039 into evt-grn-1039 and INV-1002 into evt-inv-1002.
func eventID(number string) string { return "evt-" + strings.ToLower(number) }

const truncateAll = `
TRUNCATE supplier, purchase_order, purchase_order_line, goods_receipt, goods_receipt_line,
         invoice, invoice_line, exception, backorder, audit_event, processed_event
RESTART IDENTITY CASCADE`

// Run reseeds the database and prints the PASS/FAIL table. With ifEmpty it does
// nothing when data already exists. It returns an error if any row fails.
func Run(ctx context.Context, pool *pgxpool.Pool, cfg config.Config, ifEmpty bool, out io.Writer) error {
	if ifEmpty {
		var any bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM supplier)`).Scan(&any); err != nil {
			return err
		}
		if any {
			fmt.Fprintln(out, "seed: data already present, nothing to do")
			return nil
		}
	}

	// TRUNCATE does not fire the audit trigger's row-level hooks, so this can reset the audit table.
	if _, err := pool.Exec(ctx, truncateAll); err != nil {
		return err
	}
	for _, s := range suppliers {
		if _, err := pool.Exec(ctx, `INSERT INTO supplier (code, name, terms_days) VALUES ($1, $2, $3)`,
			s.code, s.name, s.terms); err != nil {
			return err
		}
	}
	for _, p := range pos {
		if _, err := pool.Exec(ctx, `
WITH new_po AS (
  INSERT INTO purchase_order (po_number, supplier_id)
  SELECT $1, id FROM supplier WHERE code = $2 RETURNING id
)
INSERT INTO purchase_order_line (po_id, line_no, description, qty_ordered, unit_price)
SELECT id, 1, $3, $4::numeric, $5::numeric FROM new_po`, p.number, p.supplier, p.desc, p.qty, p.price); err != nil {
			return err
		}
	}

	h := &webhook.Handler{Pool: pool, Cfg: cfg}
	ingest := func(number string, body []byte) error {
		code, resp := h.Ingest(ctx, eventID(number), body)
		if code != 201 {
			return fmt.Errorf("seed %s: webhook returned %d: %v", number, code, resp)
		}
		return nil
	}
	for _, g := range grns {
		if err := ingest(g.number, grnBody(g)); err != nil {
			return err
		}
	}
	for _, inv := range invoices {
		if err := ingest(inv.number, invoiceBody(inv)); err != nil {
			return err
		}
	}

	failed := 0
	fmt.Fprintf(out, "%-12s | %-18s | %-18s | %s\n", "invoice", "expected reason", "actual reason", "result")
	for _, inv := range invoices {
		actual := matched
		var reason *string
		if err := pool.QueryRow(ctx, `
SELECT e.reason_code FROM invoice i
LEFT JOIN exception e ON e.invoice_id = i.id AND e.status = 'open'
WHERE i.invoice_number = $1`, inv.number).Scan(&reason); err != nil {
			return err
		}
		if reason != nil {
			actual = *reason
		}
		result := "PASS"
		if actual != inv.expected {
			result, failed = "FAIL", failed+1
		}
		fmt.Fprintf(out, "%-12s | %-18s | %-18s | %s\n", inv.number, inv.expected, actual, result)
	}

	var blocked, matchedN int
	var atStake string
	if err := pool.QueryRow(ctx, `
SELECT count(*) FILTER (WHERE status = 'blocked'),
       COALESCE(sum(total) FILTER (WHERE status = 'blocked'), 0)::text,
       count(*) FILTER (WHERE status = 'matched')
FROM invoice`).Scan(&blocked, &atStake, &matchedN); err != nil {
		return err
	}
	fmt.Fprintf(out, "\n%d blocked, %s at stake, %d matched\n", blocked, format.Rupees(decimal.RequireFromString(atStake)), matchedN)

	if failed > 0 {
		return fmt.Errorf("%d of %d invoices failed", failed, len(invoices))
	}
	return nil
}
