// Package persist is the only place that turns database rows into a matching
// Snapshot and a matching Result back into rows.
package persist

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"invoice-triage/internal/audit"
	"invoice-triage/internal/db"
	"invoice-triage/internal/matching"
)

const SystemActor = "system"

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// LoadSnapshot reads an invoice with its PO lines and every GRN (posted and void) on its PO.
func LoadSnapshot(ctx context.Context, q db.Querier, invoiceID int64) (matching.Snapshot, error) {
	var s matching.Snapshot
	err := q.QueryRow(ctx, `
SELECT i.invoice_number, i.po_number, i.invoice_date, i.due_date, sp.terms_days
FROM invoice i JOIN supplier sp ON sp.id = i.supplier_id
WHERE i.id = $1`, invoiceID).Scan(&s.InvoiceNumber, &s.PONumber, &s.InvoiceDate, &s.DueDate, &s.TermsDays)
	if err != nil {
		return s, fmt.Errorf("load invoice %d: %w", invoiceID, err)
	}

	if s.Lines, err = invoiceLines(ctx, q, invoiceID); err != nil {
		return s, err
	}
	if s.POLines, err = poLines(ctx, q, s.PONumber); err != nil {
		return s, err
	}
	s.Receipts, err = receipts(ctx, q, s.PONumber)
	return s, err
}

func invoiceLines(ctx context.Context, q db.Querier, invoiceID int64) ([]matching.InvoiceLine, error) {
	rows, err := q.Query(ctx, `
SELECT po_line_id, qty_invoiced::text, unit_price::text
FROM invoice_line WHERE invoice_id = $1 ORDER BY line_no`, invoiceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []matching.InvoiceLine
	for rows.Next() {
		var l matching.InvoiceLine
		var qty, price string
		if err := rows.Scan(&l.POLineID, &qty, &price); err != nil {
			return nil, err
		}
		l.Qty, l.UnitPrice = dec(qty), dec(price)
		out = append(out, l)
	}
	return out, rows.Err()
}

func poLines(ctx context.Context, q db.Querier, poNumber string) ([]matching.POLine, error) {
	rows, err := q.Query(ctx, `
SELECT l.id, l.line_no, l.description, l.qty_ordered::text, l.unit_price::text
FROM purchase_order_line l JOIN purchase_order p ON p.id = l.po_id
WHERE p.po_number = $1 ORDER BY l.line_no`, poNumber)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []matching.POLine
	for rows.Next() {
		var l matching.POLine
		var ordered, price string
		if err := rows.Scan(&l.ID, &l.LineNo, &l.Description, &ordered, &price); err != nil {
			return nil, err
		}
		l.Ordered, l.UnitPrice = dec(ordered), dec(price)
		out = append(out, l)
	}
	return out, rows.Err()
}

func receipts(ctx context.Context, q db.Querier, poNumber string) ([]matching.Receipt, error) {
	rows, err := q.Query(ctx, `
SELECT g.id, g.grn_number, g.delivery_note_no, g.received_at, g.status
FROM goods_receipt g JOIN purchase_order p ON p.id = g.po_id
WHERE p.po_number = $1 ORDER BY g.received_at, g.grn_number`, poNumber)
	if err != nil {
		return nil, err
	}
	var out []matching.Receipt
	index := map[int64]int{}
	for rows.Next() {
		var id int64
		var r matching.Receipt
		var at time.Time
		if err := rows.Scan(&id, &r.GRNNumber, &r.DeliveryNote, &at, &r.Status); err != nil {
			rows.Close()
			return nil, err
		}
		r.ReceivedAt = at
		index[id] = len(out)
		out = append(out, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	lines, err := q.Query(ctx, `
SELECT l.grn_id, l.po_line_id, l.qty_received::text
FROM goods_receipt_line l
JOIN goods_receipt g ON g.id = l.grn_id
JOIN purchase_order p ON p.id = g.po_id
WHERE p.po_number = $1 ORDER BY l.id`, poNumber)
	if err != nil {
		return nil, err
	}
	defer lines.Close()
	for lines.Next() {
		var grnID int64
		var l matching.ReceiptLine
		var qty string
		if err := lines.Scan(&grnID, &l.POLineID, &qty); err != nil {
			return nil, err
		}
		l.Qty = dec(qty)
		i := index[grnID]
		out[i].Lines = append(out[i].Lines, l)
	}
	return out, lines.Err()
}

// Rematch loads the invoice, evaluates it and saves the result. Run it inside
// the caller's transaction.
func Rematch(ctx context.Context, q db.Querier, cfg matching.Config, invoiceID int64) (matching.Result, error) {
	snap, err := LoadSnapshot(ctx, q, invoiceID)
	if err != nil {
		return matching.Result{}, err
	}
	res := matching.Evaluate(snap, cfg)
	return res, SaveResult(ctx, q, invoiceID, res)
}

// SaveResult records a match outcome (SPEC §3, "Persistence of a match result").
func SaveResult(ctx context.Context, q db.Querier, invoiceID int64, res matching.Result) error {
	var prev, total string
	if err := q.QueryRow(ctx, `SELECT status, total::text FROM invoice WHERE id = $1 FOR UPDATE`,
		invoiceID).Scan(&prev, &total); err != nil {
		return err
	}

	if res.Matched {
		// A match closes any exception still open: nothing is left to triage.
		if _, err := q.Exec(ctx, `
UPDATE exception SET status = 'resolved', resolved_at = now(), resolved_by = $2
WHERE invoice_id = $1 AND status = 'open'`, invoiceID, SystemActor); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE invoice SET status = 'matched' WHERE id = $1`, invoiceID); err != nil {
			return err
		}
		return audit.Write(ctx, q, audit.Event{
			EntityType: audit.EntityInvoice, EntityID: invoiceID, Actor: SystemActor, Action: "match.recorded",
			Note:   "All three documents agree.",
			Before: map[string]string{"status": prev}, After: map[string]string{"status": "matched"},
		})
	}

	evidence, err := json.Marshal(res.Evidence)
	if err != nil {
		return err
	}
	// The partial unique index allows one open exception per invoice; if one is
	// already open it stays as it is.
	if _, err := q.Exec(ctx, `
INSERT INTO exception (invoice_id, reason_code, next_action, headline, evidence, amount_at_stake)
VALUES ($1, $2, $3, $4, $5::jsonb, $6::numeric)
ON CONFLICT (invoice_id) WHERE status = 'open' DO NOTHING`,
		invoiceID, string(res.Reason), res.NextAction, res.Headline, string(evidence), total); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE invoice SET status = 'blocked' WHERE id = $1`, invoiceID); err != nil {
		return err
	}
	return audit.Write(ctx, q, audit.Event{
		EntityType: audit.EntityInvoice, EntityID: invoiceID, Actor: SystemActor, Action: "match.recorded",
		ReasonCode: string(res.Reason), Note: res.Headline,
		Before: map[string]string{"status": prev},
		After:  map[string]any{"status": "blocked", "next_action": res.NextAction, "evidence": res.Evidence},
	})
}
