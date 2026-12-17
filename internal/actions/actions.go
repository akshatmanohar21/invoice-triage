// Package actions holds the four actions of SPEC §4. Run opens one transaction,
// locks the open exception, checks it, runs the one action for its reason, and
// commits. Each action writes exactly one action.* audit event.
package actions

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"

	"invoice-triage/internal/audit"
	"invoice-triage/internal/config"
	"invoice-triage/internal/db"
	"invoice-triage/internal/matching"
	"invoice-triage/internal/persist"
)

// Error carries the HTTP status the handler should return.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

func fail(status int, format string, a ...any) error {
	return &Error{Status: status, Message: fmt.Sprintf(format, a...)}
}

// allowed maps each reason code to its single action.
var allowed = map[matching.Reason]string{
	matching.DuplicateReceipt: matching.ActionVoidDuplicateGRN,
	matching.LateReceipt:      matching.ActionResetDueDate,
	matching.PartialReceipt:   matching.ActionPartApprove,
	matching.PriceMismatch:    matching.ActionDisputePrice,
}

type openException struct {
	ID     int64
	Reason matching.Reason
	Status string
}

// Run executes the action for the invoice's open exception. expected is the
// reason code the page was showing; a mismatch is a 422, a resolved exception a 409.
func Run(ctx context.Context, pool *pgxpool.Pool, cfg config.Config, invoiceID int64, expected string) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) // no-op after commit

	// Prefer the open exception; otherwise the latest one, which will be resolved.
	var ex openException
	err = tx.QueryRow(ctx, `
SELECT id, reason_code, status FROM exception
WHERE invoice_id = $1
ORDER BY (status = 'open') DESC, id DESC LIMIT 1
FOR UPDATE`, invoiceID).Scan(&ex.ID, &ex.Reason, &ex.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return fail(404, "no exception for invoice %d", invoiceID)
	}
	if err != nil {
		return err
	}
	if ex.Status != "open" {
		return fail(409, "exception %d is already resolved", ex.ID)
	}
	if string(ex.Reason) != expected {
		return fail(422, "expected_reason_code %q does not match the open exception (%s); the allowed action is %s",
			expected, ex.Reason, allowed[ex.Reason])
	}

	mcfg := cfg.Matching()
	switch ex.Reason {
	case matching.DuplicateReceipt:
		err = voidDuplicateGRN(ctx, tx, cfg, mcfg, invoiceID, ex.ID)
	case matching.LateReceipt:
		err = resetDueDate(ctx, tx, cfg, mcfg, invoiceID, ex.ID)
	case matching.PartialReceipt:
		err = partApprove(ctx, tx, cfg, mcfg, invoiceID, ex.ID)
	case matching.PriceMismatch:
		err = disputePrice(ctx, tx, cfg, mcfg, invoiceID, ex.ID)
	default:
		err = fail(500, "unknown reason code %s", ex.Reason)
	}
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// current re-evaluates the invoice against live data and insists the same
// reason still applies. If not, the page and the data have drifted apart.
func current(ctx context.Context, q db.Querier, mcfg matching.Config, invoiceID int64, want matching.Reason) (matching.Snapshot, matching.Result, error) {
	snap, err := persist.LoadSnapshot(ctx, q, invoiceID)
	if err != nil {
		return snap, matching.Result{}, err
	}
	res := matching.Evaluate(snap, mcfg)
	if res.Reason != want {
		return snap, res, fail(409, "the documents changed since this exception was recorded; reload the page")
	}
	return snap, res, nil
}

func closeException(ctx context.Context, q db.Querier, cfg config.Config, exceptionID int64) error {
	_, err := q.Exec(ctx, `
UPDATE exception SET status = 'resolved', resolved_at = now(), resolved_by = $2 WHERE id = $1`,
		exceptionID, cfg.Actor)
	return err
}

// VOID_DUPLICATE_GRN: void the later of the two GRNs sharing the delivery note, then re-match.
func voidDuplicateGRN(ctx context.Context, tx pgx.Tx, cfg config.Config, mcfg matching.Config, invoiceID, exID int64) error {
	_, res, err := current(ctx, tx, mcfg, invoiceID, matching.DuplicateReceipt)
	if err != nil {
		return err
	}
	dup := res.Evidence.Duplicate
	var grnID int64
	err = tx.QueryRow(ctx, `
UPDATE goods_receipt SET status = 'void'
WHERE grn_number = $1 AND status = 'posted' RETURNING id`, dup.VoidGRN).Scan(&grnID)
	if err != nil {
		return err
	}
	if err := audit.Write(ctx, tx, audit.Event{
		EntityType: audit.EntityGRN, EntityID: grnID, Actor: cfg.Actor, Action: "action.void_duplicate_grn",
		ReasonCode: string(matching.DuplicateReceipt),
		Note:       fmt.Sprintf("Voided %s, kept %s (delivery note %s).", dup.VoidGRN, dup.KeepGRN, dup.DeliveryNote),
		Before:     map[string]string{"grn": dup.VoidGRN, "status": "posted"},
		After:      map[string]string{"grn": dup.VoidGRN, "status": "void", "kept_grn": dup.KeepGRN},
	}); err != nil {
		return err
	}
	// Close first: the re-match may need to open a fresh exception.
	if err := closeException(ctx, tx, cfg, exID); err != nil {
		return err
	}
	_, err = persist.Rematch(ctx, tx, mcfg, invoiceID)
	return err
}

// RESET_DUE_DATE: due date = latest posted receipt + supplier terms; approve the full total.
func resetDueDate(ctx context.Context, tx pgx.Tx, cfg config.Config, mcfg matching.Config, invoiceID, exID int64) error {
	_, res, err := current(ctx, tx, mcfg, invoiceID, matching.LateReceipt)
	if err != nil {
		return err
	}
	newDue, err := time.Parse("2006-01-02", res.Evidence.Late.RecomputedDueDay)
	if err != nil {
		return err
	}
	var oldDue time.Time
	var total string
	err = tx.QueryRow(ctx, `
UPDATE invoice i SET due_date = $2, approved_amount = i.total, status = 'resolved'
FROM invoice old WHERE i.id = old.id AND i.id = $1
RETURNING old.due_date, i.total::text`, invoiceID, newDue).Scan(&oldDue, &total)
	if err != nil {
		return err
	}
	if err := closeException(ctx, tx, cfg, exID); err != nil {
		return err
	}
	return audit.Write(ctx, tx, audit.Event{
		EntityType: audit.EntityInvoice, EntityID: invoiceID, Actor: cfg.Actor, Action: "action.reset_due_date",
		ReasonCode: string(matching.LateReceipt),
		Note:       "Payment clock restarted at the receipt date.",
		Before:     map[string]string{"due_date": oldDue.Format("2006-01-02")},
		After:      map[string]string{"due_date": newDue.Format("2006-01-02"), "approved_amount": total},
	})
}

// Short is one invoice line that arrived short.
type Short struct {
	POLineID    int64
	LineNo      int
	Description string
	Open        decimal.Decimal
}

// Approval is what PART_APPROVE will approve: min(invoiced, received) per line,
// with tax spread pro rata over the approved share of the subtotal.
type Approval struct {
	Approved     decimal.Decimal // money, rounded to 2 places
	ApprovedQty  decimal.Decimal
	InvoicedQty  decimal.Decimal
	BackorderQty decimal.Decimal
	Short        []Short
}

// ApprovalFor is shared by the action and by the button label, so the screen
// states exactly what the code will do.
func ApprovalFor(snap matching.Snapshot, subtotal, tax decimal.Decimal) Approval {
	received := matching.Received(snap)
	poLine := map[int64]matching.POLine{}
	for _, p := range snap.POLines {
		poLine[p.ID] = p
	}
	var a Approval
	approvedSub := decimal.Zero
	for _, l := range snap.Lines {
		qty := decimal.Min(l.Qty, received[l.POLineID])
		approvedSub = approvedSub.Add(qty.Mul(l.UnitPrice))
		a.ApprovedQty = a.ApprovedQty.Add(qty)
		a.InvoicedQty = a.InvoicedQty.Add(l.Qty)
		if open := l.Qty.Sub(received[l.POLineID]); open.Sign() > 0 {
			a.BackorderQty = a.BackorderQty.Add(open)
			po := poLine[l.POLineID]
			a.Short = append(a.Short, Short{l.POLineID, po.LineNo, po.Description, open})
		}
	}
	approvedTax := decimal.Zero
	if !subtotal.IsZero() {
		approvedTax = tax.Mul(approvedSub).Div(subtotal)
	}
	a.Approved = approvedSub.Add(approvedTax).Round(2)
	return a
}

// PART_APPROVE: approve what arrived and open a backorder for the rest.
func partApprove(ctx context.Context, tx pgx.Tx, cfg config.Config, mcfg matching.Config, invoiceID, exID int64) error {
	snap, _, err := current(ctx, tx, mcfg, invoiceID, matching.PartialReceipt)
	if err != nil {
		return err
	}
	var total, subtotal, tax decimal.Decimal
	var totalS, subS, taxS string
	if err := tx.QueryRow(ctx, `SELECT total::text, subtotal::text, tax_amount::text FROM invoice WHERE id = $1`,
		invoiceID).Scan(&totalS, &subS, &taxS); err != nil {
		return err
	}
	total, subtotal, tax = decimal.RequireFromString(totalS), decimal.RequireFromString(subS), decimal.RequireFromString(taxS)
	a := ApprovalFor(snap, subtotal, tax)

	for _, sh := range a.Short {
		if _, err := tx.Exec(ctx, `
INSERT INTO backorder (po_line_id, invoice_id, qty_open, note) VALUES ($1, $2, $3::numeric, $4)`,
			sh.POLineID, invoiceID, sh.Open.String(),
			fmt.Sprintf("%s line %d (%s): %s still to be delivered.", snap.PONumber, sh.LineNo, sh.Description, sh.Open.String())); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE invoice SET approved_amount = $2::numeric, status = 'resolved' WHERE id = $1`,
		invoiceID, a.Approved.StringFixed(2)); err != nil {
		return err
	}
	if err := closeException(ctx, tx, cfg, exID); err != nil {
		return err
	}
	return audit.Write(ctx, tx, audit.Event{
		EntityType: audit.EntityInvoice, EntityID: invoiceID, Actor: cfg.Actor, Action: "action.part_approve",
		ReasonCode: string(matching.PartialReceipt),
		Note:       "Approved the received quantity and opened a backorder for the rest.",
		Before:     map[string]string{"total": total.StringFixed(2)},
		After:      map[string]string{"approved_amount": a.Approved.StringFixed(2), "backorder_qty": a.BackorderQty.String()},
	})
}

// DISPUTE_PRICE: dispute the price variance; nothing is approved for payment.
func disputePrice(ctx context.Context, tx pgx.Tx, cfg config.Config, mcfg matching.Config, invoiceID, exID int64) error {
	_, res, err := current(ctx, tx, mcfg, invoiceID, matching.PriceMismatch)
	if err != nil {
		return err
	}
	type lineVariance struct {
		POLineNo int    `json:"po_line_no"`
		Delta    string `json:"delta_per_unit"`
		Variance string `json:"variance"`
	}
	disputed := decimal.Zero
	var lines []lineVariance
	for _, l := range res.Evidence.Lines {
		disputed = disputed.Add(l.Variance.Abs())
		lines = append(lines, lineVariance{l.POLineNo, l.Delta.String(), l.Variance.Abs().String()})
	}
	if _, err := tx.Exec(ctx, `UPDATE invoice SET dispute_amount = $2::numeric, status = 'disputed' WHERE id = $1`,
		invoiceID, disputed.StringFixed(2)); err != nil {
		return err
	}
	if err := closeException(ctx, tx, cfg, exID); err != nil {
		return err
	}
	return audit.Write(ctx, tx, audit.Event{
		EntityType: audit.EntityInvoice, EntityID: invoiceID, Actor: cfg.Actor, Action: "action.dispute_price",
		ReasonCode: string(matching.PriceMismatch),
		Note:       "Price variance disputed with the supplier. Nothing approved for payment.",
		Before:     map[string]any{"dispute_amount": nil},
		After:      map[string]any{"dispute_amount": disputed.StringFixed(2), "lines": lines},
	})
}
