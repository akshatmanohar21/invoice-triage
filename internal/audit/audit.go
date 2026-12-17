// Package audit writes and reads audit_event. There is no update or delete here,
// and the database trigger would refuse one anyway.
package audit

import (
	"context"
	"encoding/json"
	"time"

	"invoice-triage/internal/db"
)

const (
	EntityInvoice   = "invoice"
	EntityGRN       = "goods_receipt"
	EntityException = "exception"
)

type Event struct {
	EntityType string
	EntityID   int64
	Actor      string
	Action     string
	ReasonCode string // empty is stored as NULL
	Note       string // empty is stored as NULL
	Before     any    // nil is stored as NULL
	After      any
}

func Write(ctx context.Context, q db.Querier, e Event) error {
	before, err := jsonOrNil(e.Before)
	if err != nil {
		return err
	}
	after, err := jsonOrNil(e.After)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `
INSERT INTO audit_event (entity_type, entity_id, actor, action, reason_code, note, before, after)
VALUES ($1, $2, $3, $4, NULLIF($5, ''), NULLIF($6, ''), $7::jsonb, $8::jsonb)`,
		e.EntityType, e.EntityID, e.Actor, e.Action, e.ReasonCode, e.Note, before, after)
	return err
}

func jsonOrNil(v any) (*string, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	s := string(b)
	return &s, nil
}

// Row is one audit line as shown on screen. Before and After are compact JSON.
type Row struct {
	ID         int64
	EntityType string
	EntityID   int64
	Actor      string
	Action     string
	ReasonCode string
	Note       string
	Before     string
	After      string
	CreatedAt  time.Time
}

const selectCols = `
SELECT id, entity_type, entity_id, actor, action,
       COALESCE(reason_code, ''), COALESCE(note, ''),
       COALESCE(before::text, ''), COALESCE(after::text, ''), created_at
FROM audit_event`

// ListByInvoice returns the trail for one invoice: its own events, its
// exceptions' events and events on the GRNs of its PO. Newest first.
func ListByInvoice(ctx context.Context, q db.Querier, invoiceID int64) ([]Row, error) {
	return list(ctx, q, selectCols+`
WHERE (entity_type = 'invoice' AND entity_id = $1)
   OR (entity_type = 'exception' AND entity_id IN (SELECT id FROM exception WHERE invoice_id = $1))
   OR (entity_type = 'goods_receipt' AND entity_id IN (
         SELECT g.id FROM goods_receipt g
         JOIN purchase_order p ON p.id = g.po_id
         JOIN invoice i ON i.po_number = p.po_number
         WHERE i.id = $1))
ORDER BY created_at DESC, id DESC`, invoiceID)
}

// ListAll returns the global trail, newest first.
func ListAll(ctx context.Context, q db.Querier, limit int) ([]Row, error) {
	return list(ctx, q, selectCols+` ORDER BY created_at DESC, id DESC LIMIT $1`, limit)
}

func list(ctx context.Context, q db.Querier, sql string, args ...any) ([]Row, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		var r Row
		if err := rows.Scan(&r.ID, &r.EntityType, &r.EntityID, &r.Actor, &r.Action,
			&r.ReasonCode, &r.Note, &r.Before, &r.After, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
