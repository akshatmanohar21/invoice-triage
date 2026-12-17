// Package webhook is POST /webhooks/erp: validate, idempotency, insert, match.
package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"

	"invoice-triage/internal/audit"
	"invoice-triage/internal/config"
	"invoice-triage/internal/db"
	"invoice-triage/internal/persist"
)

type Handler struct {
	Pool *pgxpool.Pool
	Cfg  config.Config
}

type envelope struct {
	EventType  string          `json:"event_type"`
	OccurredAt string          `json:"occurred_at"`
	Payload    json.RawMessage `json:"payload"`
}

type invoicePayload struct {
	InvoiceNumber string           `json:"invoice_number"`
	SupplierCode  string           `json:"supplier_code"`
	PONumber      string           `json:"po_number"`
	InvoiceDate   string           `json:"invoice_date"`
	TaxAmount     *decimal.Decimal `json:"tax_amount"`
	Subtotal      *decimal.Decimal `json:"subtotal"`
	Total         *decimal.Decimal `json:"total"`
	Lines         []struct {
		LineNo    int             `json:"line_no"`
		POLineNo  int             `json:"po_line_no"`
		Qty       decimal.Decimal `json:"qty"`
		UnitPrice decimal.Decimal `json:"unit_price"`
	} `json:"lines"`
}

type grnPayload struct {
	GRNNumber    string `json:"grn_number"`
	PONumber     string `json:"po_number"`
	DeliveryNote string `json:"delivery_note_no"`
	ReceivedAt   string `json:"received_at"`
	Lines        []struct {
		POLineNo    int             `json:"po_line_no"`
		QtyReceived decimal.Decimal `json:"qty_received"`
	} `json:"lines"`
}

// apiError is a rejected request: the HTTP status, a message and the offending field.
type apiError struct {
	Status int
	Msg    string
	Field  string
}

func (e *apiError) Error() string { return e.Msg }

func invalid(field, format string, a ...any) error {
	return &apiError{Status: http.StatusUnprocessableEntity, Msg: fmt.Sprintf(format, a...), Field: field}
}

// errRetry means a concurrent request won a unique key; run again and take the duplicate path.
var errRetry = errors.New("retry")

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "cannot read body", http.StatusBadRequest)
		return
	}
	code, out := h.Ingest(r.Context(), r.Header.Get("X-Event-Id"), body)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(out)
}

// Ingest handles one event and returns the status code and JSON body. The seed
// calls it too, so seeded documents take exactly the webhook path.
func (h *Handler) Ingest(ctx context.Context, eventID string, body []byte) (int, map[string]any) {
	var code int
	var out map[string]any
	for attempt := 0; attempt < 2; attempt++ {
		var err error
		code, out, err = h.process(ctx, eventID, body)
		if err == nil {
			return code, out
		}
		var ae *apiError
		switch {
		case errors.As(err, &ae):
			out := map[string]any{"error": ae.Msg, "actions_taken": 0}
			if ae.Field != "" {
				out["field"] = ae.Field
			}
			return ae.Status, out
		case errors.Is(err, errRetry):
			continue
		default:
			return http.StatusInternalServerError, map[string]any{"error": "internal_error", "actions_taken": 0}
		}
	}
	return code, out
}

func (h *Handler) process(ctx context.Context, eventID string, body []byte) (int, map[string]any, error) {
	if strings.TrimSpace(eventID) == "" {
		return 0, nil, invalid("X-Event-Id", "X-Event-Id header is required")
	}
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return 0, nil, &apiError{Status: http.StatusBadRequest, Msg: "body is not valid JSON"}
	}
	if env.EventType != "invoice.created" && env.EventType != "grn.posted" {
		return 0, nil, invalid("event_type", "event_type must be invoice.created or grn.posted")
	}
	hash := PayloadHash(body)

	tx, err := h.Pool.Begin(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback(ctx)

	// 1 and 2: a known event id is a replay (same hash) or a conflict (different hash).
	var known string
	err = tx.QueryRow(ctx, `SELECT payload_hash FROM processed_event WHERE event_id = $1`, eventID).Scan(&known)
	if err == nil {
		if known != hash {
			return http.StatusConflict, map[string]any{"error": "event_id_reused_with_different_payload", "actions_taken": 0}, nil
		}
		entType, entID := entityForEvent(ctx, tx, eventID)
		if err := audit.Write(ctx, tx, audit.Event{
			EntityType: entType, EntityID: entID, Actor: "system", Action: "webhook.replayed_ignored",
			Note:  fmt.Sprintf("Event %s was already processed; nothing changed.", eventID),
			After: map[string]string{"event_id": eventID, "event_type": env.EventType, "payload_hash": hash},
		}); err != nil {
			return 0, nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, map[string]any{"status": "duplicate", "event_id": eventID, "actions_taken": 0}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, err
	}

	var code int
	var out map[string]any
	if env.EventType == "invoice.created" {
		code, out, err = h.invoiceCreated(ctx, tx, eventID, hash, env)
	} else {
		code, out, err = h.grnPosted(ctx, tx, eventID, hash, env)
	}
	if err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23505" {
			return 0, nil, errRetry
		}
		return 0, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, nil, err
	}
	return code, out, nil
}

// entityForEvent finds the document a processed event created.
func entityForEvent(ctx context.Context, q db.Querier, eventID string) (string, int64) {
	var id int64
	if q.QueryRow(ctx, `SELECT id FROM invoice WHERE source_event_id = $1`, eventID).Scan(&id) == nil {
		return audit.EntityInvoice, id
	}
	if q.QueryRow(ctx, `SELECT id FROM goods_receipt WHERE source_event_id = $1`, eventID).Scan(&id) == nil {
		return audit.EntityGRN, id
	}
	return "processed_event", 0
}

func recordEvent(ctx context.Context, q db.Querier, eventID, eventType, hash string) error {
	_, err := q.Exec(ctx, `INSERT INTO processed_event (event_id, event_type, payload_hash) VALUES ($1, $2, $3)`,
		eventID, eventType, hash)
	return err
}

func ignoreDuplicateKey(ctx context.Context, q db.Querier, entType string, entID int64, eventID, key string) (int, map[string]any, error) {
	err := audit.Write(ctx, q, audit.Event{
		EntityType: entType, EntityID: entID, Actor: "system", Action: "webhook.ignored_duplicate_business_key",
		Note:  fmt.Sprintf("Event %s carried %s, which already exists; nothing changed.", eventID, key),
		After: map[string]string{"event_id": eventID, "business_key": key},
	})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, map[string]any{"status": "duplicate_business_key", "event_id": eventID, "actions_taken": 0}, nil
}

func parseDate(field, v string) (time.Time, error) {
	t, err := time.Parse("2006-01-02", v)
	if err != nil {
		return t, invalid(field, "%s must be a date like 2026-12-31", field)
	}
	return t, nil
}

// lookupPO returns the PO id, its currency and a line_no to id map.
func lookupPO(ctx context.Context, q db.Querier, poNumber string) (poID int64, currency string, lines map[int]int64, err error) {
	err = q.QueryRow(ctx, `SELECT id, currency FROM purchase_order WHERE po_number = $1`, poNumber).Scan(&poID, &currency)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", nil, invalid("po_number", "PO %q does not exist", poNumber)
	}
	if err != nil {
		return
	}
	rows, err := q.Query(ctx, `SELECT line_no, id FROM purchase_order_line WHERE po_id = $1`, poID)
	if err != nil {
		return
	}
	defer rows.Close()
	lines = map[int]int64{}
	for rows.Next() {
		var n int
		var id int64
		if err = rows.Scan(&n, &id); err != nil {
			return
		}
		lines[n] = id
	}
	err = rows.Err()
	return
}

func (h *Handler) invoiceCreated(ctx context.Context, tx pgx.Tx, eventID, hash string, env envelope) (int, map[string]any, error) {
	var p invoicePayload
	if err := json.Unmarshal(env.Payload, &p); err != nil {
		return 0, nil, invalid("payload", "payload is not a valid invoice.created payload: %v", err)
	}
	if strings.TrimSpace(p.InvoiceNumber) == "" {
		return 0, nil, invalid("invoice_number", "invoice_number is required")
	}

	// 3: business key already exists under a different event id.
	var existing int64
	err := tx.QueryRow(ctx, `SELECT id FROM invoice WHERE invoice_number = $1`, p.InvoiceNumber).Scan(&existing)
	if err == nil {
		return ignoreDuplicateKey(ctx, tx, audit.EntityInvoice, existing, eventID, p.InvoiceNumber)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, err
	}

	// Validation, before anything is written.
	var supplierID int64
	var terms int
	err = tx.QueryRow(ctx, `SELECT id, terms_days FROM supplier WHERE code = $1`, p.SupplierCode).Scan(&supplierID, &terms)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, invalid("supplier_code", "supplier %q does not exist", p.SupplierCode)
	}
	if err != nil {
		return 0, nil, err
	}
	_, currency, poLines, err := lookupPO(ctx, tx, p.PONumber)
	if err != nil {
		return 0, nil, err
	}
	invDate, err := parseDate("invoice_date", p.InvoiceDate)
	if err != nil {
		return 0, nil, err
	}
	if p.TaxAmount == nil {
		return 0, nil, invalid("tax_amount", "tax_amount is required")
	}
	if len(p.Lines) == 0 {
		return 0, nil, invalid("lines", "at least one line is required")
	}
	subtotal := decimal.Zero
	seen := map[int]bool{}
	amounts := make([]decimal.Decimal, len(p.Lines))
	for i, l := range p.Lines {
		if _, ok := poLines[l.POLineNo]; !ok {
			return 0, nil, invalid(fmt.Sprintf("lines[%d].po_line_no", i), "PO %s has no line %d", p.PONumber, l.POLineNo)
		}
		if l.LineNo <= 0 || seen[l.LineNo] {
			return 0, nil, invalid(fmt.Sprintf("lines[%d].line_no", i), "line_no must be positive and unique")
		}
		seen[l.LineNo] = true
		if !l.Qty.IsPositive() {
			return 0, nil, invalid(fmt.Sprintf("lines[%d].qty", i), "qty must be greater than zero")
		}
		if l.UnitPrice.IsNegative() {
			return 0, nil, invalid(fmt.Sprintf("lines[%d].unit_price", i), "unit_price must not be negative")
		}
		amounts[i] = l.Qty.Mul(l.UnitPrice).Round(2)
		subtotal = subtotal.Add(amounts[i])
	}
	tol := decimal.RequireFromString("0.01")
	if p.Subtotal != nil && p.Subtotal.Sub(subtotal).Abs().GreaterThan(tol) {
		return 0, nil, invalid("subtotal", "subtotal %s does not match the lines (%s)", p.Subtotal, subtotal)
	}
	total := subtotal.Add(*p.TaxAmount)
	if p.Total != nil && p.Total.Sub(total).Abs().GreaterThan(tol) {
		return 0, nil, invalid("total", "total %s does not match subtotal plus tax (%s)", p.Total, total)
	}

	// Insert. Subtotal, total and due date are computed here, never trusted from the client.
	if err := recordEvent(ctx, tx, eventID, env.EventType, hash); err != nil {
		return 0, nil, err
	}
	var invoiceID int64
	err = tx.QueryRow(ctx, `
INSERT INTO invoice (invoice_number, supplier_id, po_number, invoice_date, due_date, currency,
                     subtotal, tax_amount, total, source_event_id)
VALUES ($1, $2, $3, $4, $5, $6, $7::numeric, $8::numeric, $9::numeric, $10)
RETURNING id`,
		p.InvoiceNumber, supplierID, p.PONumber, invDate, invDate.AddDate(0, 0, terms), currency,
		subtotal.StringFixed(2), p.TaxAmount.StringFixed(2), total.StringFixed(2), eventID).Scan(&invoiceID)
	if err != nil {
		return 0, nil, err
	}
	for i, l := range p.Lines {
		if _, err := tx.Exec(ctx, `
INSERT INTO invoice_line (invoice_id, line_no, po_line_id, qty_invoiced, unit_price, amount)
VALUES ($1, $2, $3, $4::numeric, $5::numeric, $6::numeric)`,
			invoiceID, l.LineNo, poLines[l.POLineNo], l.Qty.String(), l.UnitPrice.StringFixed(2), amounts[i].StringFixed(2)); err != nil {
			return 0, nil, err
		}
	}

	res, err := persist.Rematch(ctx, tx, h.Cfg.Matching(), invoiceID)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, map[string]any{
		"status": "created", "event_id": eventID, "invoice_number": p.InvoiceNumber,
		"outcome": outcome(res.Matched), "reason_code": string(res.Reason), "actions_taken": 1,
	}, nil
}

func outcome(matched bool) string {
	if matched {
		return "matched"
	}
	return "blocked"
}

func (h *Handler) grnPosted(ctx context.Context, tx pgx.Tx, eventID, hash string, env envelope) (int, map[string]any, error) {
	var p grnPayload
	if err := json.Unmarshal(env.Payload, &p); err != nil {
		return 0, nil, invalid("payload", "payload is not a valid grn.posted payload: %v", err)
	}
	if strings.TrimSpace(p.GRNNumber) == "" {
		return 0, nil, invalid("grn_number", "grn_number is required")
	}

	var existing int64
	err := tx.QueryRow(ctx, `SELECT id FROM goods_receipt WHERE grn_number = $1`, p.GRNNumber).Scan(&existing)
	if err == nil {
		return ignoreDuplicateKey(ctx, tx, audit.EntityGRN, existing, eventID, p.GRNNumber)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, err
	}

	poID, _, poLines, err := lookupPO(ctx, tx, p.PONumber)
	if err != nil {
		return 0, nil, err
	}
	if strings.TrimSpace(p.DeliveryNote) == "" {
		return 0, nil, invalid("delivery_note_no", "delivery_note_no is required")
	}
	receivedAt, err := parseDate("received_at", p.ReceivedAt)
	if err != nil {
		return 0, nil, err
	}
	if len(p.Lines) == 0 {
		return 0, nil, invalid("lines", "at least one line is required")
	}
	for i, l := range p.Lines {
		if _, ok := poLines[l.POLineNo]; !ok {
			return 0, nil, invalid(fmt.Sprintf("lines[%d].po_line_no", i), "PO %s has no line %d", p.PONumber, l.POLineNo)
		}
		if !l.QtyReceived.IsPositive() {
			return 0, nil, invalid(fmt.Sprintf("lines[%d].qty_received", i), "qty_received must be greater than zero")
		}
	}

	if err := recordEvent(ctx, tx, eventID, env.EventType, hash); err != nil {
		return 0, nil, err
	}
	var grnID int64
	err = tx.QueryRow(ctx, `
INSERT INTO goods_receipt (grn_number, po_id, delivery_note_no, received_at, source_event_id)
VALUES ($1, $2, $3, $4, $5) RETURNING id`,
		p.GRNNumber, poID, p.DeliveryNote, receivedAt, eventID).Scan(&grnID)
	if err != nil {
		return 0, nil, err
	}
	for _, l := range p.Lines {
		if _, err := tx.Exec(ctx, `
INSERT INTO goods_receipt_line (grn_id, po_line_id, qty_received) VALUES ($1, $2, $3::numeric)`,
			grnID, poLines[l.POLineNo], l.QtyReceived.String()); err != nil {
			return 0, nil, err
		}
	}

	// Re-match every invoice on this PO that is currently blocked.
	ids, err := blockedInvoices(ctx, tx, p.PONumber)
	if err != nil {
		return 0, nil, err
	}
	rematched := []map[string]any{}
	for _, id := range ids {
		res, err := persist.Rematch(ctx, tx, h.Cfg.Matching(), id.id)
		if err != nil {
			return 0, nil, err
		}
		rematched = append(rematched, map[string]any{
			"invoice_number": id.number, "outcome": outcome(res.Matched), "reason_code": string(res.Reason),
		})
	}
	return http.StatusCreated, map[string]any{
		"status": "created", "event_id": eventID, "grn_number": p.GRNNumber,
		"rematched": rematched, "actions_taken": len(rematched),
	}, nil
}

type invoiceRef struct {
	id     int64
	number string
}

func blockedInvoices(ctx context.Context, q db.Querier, poNumber string) ([]invoiceRef, error) {
	rows, err := q.Query(ctx, `SELECT id, invoice_number FROM invoice WHERE po_number = $1 AND status = 'blocked' ORDER BY id`, poNumber)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []invoiceRef
	for rows.Next() {
		var r invoiceRef
		if err := rows.Scan(&r.id, &r.number); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
