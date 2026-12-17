package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"

	"invoice-triage/internal/actions"
	"invoice-triage/internal/audit"
	"invoice-triage/internal/config"
	"invoice-triage/internal/format"
	"invoice-triage/internal/matching"
	"invoice-triage/internal/persist"
	"invoice-triage/internal/webhook"
	webfs "invoice-triage/web"
)

type Server struct {
	pool  *pgxpool.Pool
	cfg   config.Config
	hook  *webhook.Handler
	pages map[string]*template.Template
}

func New(pool *pgxpool.Pool, cfg config.Config) (*Server, error) {
	pages, err := loadPages()
	if err != nil {
		return nil, err
	}
	return &Server{pool: pool, cfg: cfg, hook: &webhook.Handler{Pool: pool, Cfg: cfg}, pages: pages}, nil
}

func (s *Server) Routes() http.Handler {
	r := chi.NewRouter()
	r.Get("/", s.queue)
	r.Get("/exceptions/{invoice_id}", s.detail)
	r.Post("/exceptions/{invoice_id}/action", s.action)
	r.Get("/invoices", s.invoices)
	r.Get("/audit", s.auditPage)
	r.Method(http.MethodPost, "/webhooks/erp", s.hook)
	r.Get("/healthz", s.healthz)
	static, _ := fs.Sub(webfs.FS, "static")
	r.Handle("/static/*", http.StripPrefix("/static/", http.FileServer(http.FS(static))))
	return r
}

func (s *Server) serverError(w http.ResponseWriter, err error) {
	log.Printf("error: %v", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// optDec turns an empty string (SQL NULL via COALESCE) into nil.
func optDec(s string) *decimal.Decimal {
	if s == "" {
		return nil
	}
	d := dec(s)
	return &d
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var one int
	if err := s.pool.QueryRow(r.Context(), `SELECT 1`).Scan(&one); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"ok": false}`)
		return
	}
	fmt.Fprint(w, `{"ok": true}`)
}

// ---- queue ----

type chip struct{ Code, Label string }

type queueRow struct {
	InvoiceID     int64
	InvoiceNumber string
	Supplier      string
	PONumber      string
	ReasonCode    string
	Total         decimal.Decimal
	DaysOpen      int
}

func (s *Server) queue(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reason := r.URL.Query().Get("reason")
	if _, ok := reasonLabels[reason]; !ok {
		reason = ""
	}

	rows, err := s.pool.Query(ctx, `
SELECT i.id, i.invoice_number, sp.name, i.po_number, e.reason_code, i.total::text,
       (now()::date - e.created_at::date)
FROM exception e
JOIN invoice i ON i.id = e.invoice_id
JOIN supplier sp ON sp.id = i.supplier_id
WHERE e.status = 'open' AND ($1 = '' OR e.reason_code = $1)
ORDER BY e.amount_at_stake DESC, e.id`, reason)
	if err != nil {
		s.serverError(w, err)
		return
	}
	defer rows.Close()
	var list []queueRow
	for rows.Next() {
		var q queueRow
		var total string
		if err := rows.Scan(&q.InvoiceID, &q.InvoiceNumber, &q.Supplier, &q.PONumber, &q.ReasonCode, &total, &q.DaysOpen); err != nil {
			s.serverError(w, err)
			return
		}
		q.Total = dec(total)
		list = append(list, q)
	}
	rows.Close()

	// The summary always covers everything, whatever the chip filter.
	var blocked, matched int
	var atStake string
	if err := s.pool.QueryRow(ctx, `
SELECT (SELECT count(*) FROM exception WHERE status = 'open'),
       (SELECT COALESCE(sum(amount_at_stake), 0)::text FROM exception WHERE status = 'open'),
       (SELECT count(*) FROM invoice WHERE status = 'matched')`).Scan(&blocked, &atStake, &matched); err != nil {
		s.serverError(w, err)
		return
	}
	var chips []chip
	for _, c := range reasonOrder {
		chips = append(chips, chip{c, reasonLabels[c]})
	}
	s.render(w, "queue", map[string]any{
		"Summary": fmt.Sprintf("%d blocked, %s at stake, %d matched", blocked, format.Rupees(dec(atStake)), matched),
		"Chips":   chips,
		"Reason":  reason,
		"Rows":    list,
	})
}

// ---- detail ----

type invoiceHead struct {
	ID          int64
	Number      string
	Supplier    string
	PONumber    string
	InvoiceDate time.Time
	DueDate     time.Time
	Total       decimal.Decimal
	Subtotal    decimal.Decimal
	Tax         decimal.Decimal
	Status      string
	Approved    *decimal.Decimal
	Disputed    *decimal.Decimal
}

type exceptionView struct {
	ID         int64
	ReasonCode string
	Headline   string
	Evidence   matching.Evidence
	Status     string
	ResolvedAt time.Time
	ResolvedBy string
}

type evidenceLine struct {
	Description  string
	Ordered      decimal.Decimal
	Received     decimal.Decimal
	Invoiced     decimal.Decimal
	POPrice      decimal.Decimal
	InvoicePrice decimal.Decimal
	Variance     decimal.Decimal
}

type grnLine struct {
	Number, DeliveryNote, Status string
	Date                         time.Time
	Qty                          decimal.Decimal
}

type backorderLine struct {
	Qty  decimal.Decimal
	Note string
}

type actionView struct{ Label, Consequence string }

func (s *Server) detail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(chi.URLParam(r, "invoice_id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	var inv invoiceHead
	var total, subtotal, tax, approved, disputed string
	err = s.pool.QueryRow(ctx, `
SELECT i.id, i.invoice_number, sp.name, i.po_number, i.invoice_date, i.due_date,
       i.total::text, i.subtotal::text, i.tax_amount::text, i.status,
       COALESCE(i.approved_amount::text, ''), COALESCE(i.dispute_amount::text, '')
FROM invoice i JOIN supplier sp ON sp.id = i.supplier_id WHERE i.id = $1`, id).
		Scan(&inv.ID, &inv.Number, &inv.Supplier, &inv.PONumber, &inv.InvoiceDate, &inv.DueDate,
			&total, &subtotal, &tax, &inv.Status, &approved, &disputed)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, err)
		return
	}
	inv.Total, inv.Subtotal, inv.Tax = dec(total), dec(subtotal), dec(tax)
	inv.Approved, inv.Disputed = optDec(approved), optDec(disputed)

	// The open exception if there is one, otherwise the most recent.
	var ex exceptionView
	var evidence string
	err = s.pool.QueryRow(ctx, `
SELECT id, reason_code, headline, evidence::text, status,
       COALESCE(resolved_at, created_at), COALESCE(resolved_by, '')
FROM exception WHERE invoice_id = $1
ORDER BY (status = 'open') DESC, id DESC LIMIT 1`, id).
		Scan(&ex.ID, &ex.ReasonCode, &ex.Headline, &evidence, &ex.Status, &ex.ResolvedAt, &ex.ResolvedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, err)
		return
	}
	if err := json.Unmarshal([]byte(evidence), &ex.Evidence); err != nil {
		s.serverError(w, err)
		return
	}

	snap, err := persist.LoadSnapshot(ctx, s.pool, id)
	if err != nil {
		s.serverError(w, err)
		return
	}
	lines, grns := evidenceTables(snap)

	var back []backorderLine
	brows, err := s.pool.Query(ctx, `SELECT qty_open::text, note FROM backorder WHERE invoice_id = $1 ORDER BY id`, id)
	if err != nil {
		s.serverError(w, err)
		return
	}
	for brows.Next() {
		var q, note string
		if err := brows.Scan(&q, &note); err != nil {
			brows.Close()
			s.serverError(w, err)
			return
		}
		back = append(back, backorderLine{dec(q), note})
	}
	brows.Close()

	trail, err := audit.ListByInvoice(ctx, s.pool, id)
	if err != nil {
		s.serverError(w, err)
		return
	}
	views, err := s.auditViews(ctx, trail)
	if err != nil {
		s.serverError(w, err)
		return
	}

	var action *actionView
	if ex.Status == "open" {
		action = buildAction(ex, inv, snap)
	}
	s.render(w, "detail", map[string]any{
		"Invoice": inv, "Exception": ex, "Lines": lines, "GRNs": grns,
		"Backorders": back, "Action": action, "Audit": views,
	})
}

// evidenceTables builds the live evidence from the current documents.
func evidenceTables(snap matching.Snapshot) ([]evidenceLine, []grnLine) {
	received := matching.Received(snap)
	po := map[int64]matching.POLine{}
	for _, p := range snap.POLines {
		po[p.ID] = p
	}
	var lines []evidenceLine
	for _, l := range snap.Lines {
		p := po[l.POLineID]
		lines = append(lines, evidenceLine{
			Description: p.Description, Ordered: p.Ordered, Received: received[l.POLineID], Invoiced: l.Qty,
			POPrice: p.UnitPrice, InvoicePrice: l.UnitPrice, Variance: l.UnitPrice.Sub(p.UnitPrice).Mul(l.Qty),
		})
	}
	var grns []grnLine
	for _, rc := range snap.Receipts {
		q := decimal.Zero
		for _, l := range rc.Lines {
			q = q.Add(l.Qty)
		}
		grns = append(grns, grnLine{rc.GRNNumber, rc.DeliveryNote, rc.Status, rc.ReceivedAt, q})
	}
	return lines, grns
}

// buildAction words the button and the line under it. Both say what the code will do.
func buildAction(ex exceptionView, inv invoiceHead, snap matching.Snapshot) *actionView {
	ev := ex.Evidence
	switch matching.Reason(ex.ReasonCode) {
	case matching.DuplicateReceipt:
		if ev.Duplicate == nil {
			return nil
		}
		v := ev.Duplicate.VoidGRN
		return &actionView{"Void " + v + " and re-match", "Voids " + v + ", then re-runs the match. No other change."}
	case matching.LateReceipt:
		if ev.Late == nil {
			return nil
		}
		due, _ := time.Parse("2006-01-02", ev.Late.RecomputedDueDay)
		receipt, _ := time.Parse("2006-01-02", ev.Late.ReceiptDate)
		return &actionView{
			"Approve, due " + format.Date(due),
			fmt.Sprintf("Sets the due date to %s (receipt on %s plus %d days), records %s as approved, and closes this exception.",
				format.Date(due), format.Date(receipt), snap.TermsDays, format.Rupees(inv.Total)),
		}
	case matching.PartialReceipt:
		a := actions.ApprovalFor(snap, inv.Subtotal, inv.Tax)
		return &actionView{
			fmt.Sprintf("Approve %s of %s, open backorder for %s", format.Qty(a.ApprovedQty), format.Qty(a.InvoicedQty), format.Qty(a.BackorderQty)),
			fmt.Sprintf("Approves %s for the %s units received, opens a backorder for %s units, and approves nothing for the rest.",
				format.Rupees(a.Approved), format.Qty(a.ApprovedQty), format.Qty(a.BackorderQty)),
		}
	case matching.PriceMismatch:
		disputed := decimal.Zero
		for _, l := range ev.Lines {
			disputed = disputed.Add(l.Variance.Abs())
		}
		return &actionView{
			fmt.Sprintf("Dispute %s with %s", format.Rupees(disputed), strings.TrimSuffix(inv.Supplier, " Pvt Ltd")),
			fmt.Sprintf("Marks the invoice disputed for %s and approves nothing for payment.", format.Rupees(disputed)),
		}
	}
	return nil
}

func (s *Server) action(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "invoice_id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	err = actions.Run(r.Context(), s.pool, s.cfg, id, r.PostFormValue("expected_reason_code"))
	var ae *actions.Error
	switch {
	case errors.As(err, &ae):
		http.Error(w, ae.Message, ae.Status)
	case err != nil:
		s.serverError(w, err)
	default:
		http.Redirect(w, r, fmt.Sprintf("/exceptions/%d", id), http.StatusSeeOther)
	}
}

// ---- invoices ----

type invoiceRow struct {
	ID           int64
	Number       string
	Supplier     string
	PONumber     string
	InvoiceDate  time.Time
	DueDate      time.Time
	Total        decimal.Decimal
	Status       string
	Approved     *decimal.Decimal
	Disputed     *decimal.Decimal
	HasException bool
}

func (s *Server) invoices(w http.ResponseWriter, r *http.Request) {
	rows, err := s.pool.Query(r.Context(), `
SELECT i.id, i.invoice_number, sp.name, i.po_number, i.invoice_date, i.due_date, i.total::text, i.status,
       COALESCE(i.approved_amount::text, ''), COALESCE(i.dispute_amount::text, ''),
       EXISTS (SELECT 1 FROM exception e WHERE e.invoice_id = i.id)
FROM invoice i JOIN supplier sp ON sp.id = i.supplier_id ORDER BY i.invoice_number`)
	if err != nil {
		s.serverError(w, err)
		return
	}
	defer rows.Close()
	var list []invoiceRow
	for rows.Next() {
		var v invoiceRow
		var total, approved, disputed string
		if err := rows.Scan(&v.ID, &v.Number, &v.Supplier, &v.PONumber, &v.InvoiceDate, &v.DueDate, &total, &v.Status,
			&approved, &disputed, &v.HasException); err != nil {
			s.serverError(w, err)
			return
		}
		v.Total, v.Approved, v.Disputed = dec(total), optDec(approved), optDec(disputed)
		list = append(list, v)
	}
	s.render(w, "invoices", map[string]any{"Rows": list})
}

// ---- audit ----

type auditView struct {
	audit.Row
	Entity string
	Link   string
}

func (s *Server) auditPage(w http.ResponseWriter, r *http.Request) {
	rows, err := audit.ListAll(r.Context(), s.pool, 500)
	if err != nil {
		s.serverError(w, err)
		return
	}
	views, err := s.auditViews(r.Context(), rows)
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.render(w, "audit", map[string]any{"Rows": views})
}

// auditViews names each row's entity and links it to a detail page when one exists.
func (s *Server) auditViews(ctx context.Context, rows []audit.Row) ([]auditView, error) {
	type ref struct{ label, link string }
	invoices, grns := map[int64]ref{}, map[int64]ref{}

	ir, err := s.pool.Query(ctx, `
SELECT i.id, i.invoice_number, EXISTS (SELECT 1 FROM exception e WHERE e.invoice_id = i.id) FROM invoice i`)
	if err != nil {
		return nil, err
	}
	for ir.Next() {
		var id int64
		var num string
		var has bool
		if err := ir.Scan(&id, &num, &has); err != nil {
			ir.Close()
			return nil, err
		}
		link := ""
		if has {
			link = fmt.Sprintf("/exceptions/%d", id)
		}
		invoices[id] = ref{"Invoice " + num, link}
	}
	ir.Close()

	// A GRN links to the exception page of an invoice on the same PO, if any.
	gr, err := s.pool.Query(ctx, `
SELECT g.id, g.grn_number,
       (SELECT min(i.id) FROM invoice i JOIN exception e ON e.invoice_id = i.id WHERE i.po_number = p.po_number)
FROM goods_receipt g JOIN purchase_order p ON p.id = g.po_id`)
	if err != nil {
		return nil, err
	}
	for gr.Next() {
		var id int64
		var num string
		var inv *int64
		if err := gr.Scan(&id, &num, &inv); err != nil {
			gr.Close()
			return nil, err
		}
		link := ""
		if inv != nil {
			link = fmt.Sprintf("/exceptions/%d", *inv)
		}
		grns[id] = ref{num, link}
	}
	gr.Close()

	out := make([]auditView, 0, len(rows))
	for _, row := range rows {
		v := auditView{Row: row, Entity: fmt.Sprintf("%s %d", row.EntityType, row.EntityID)}
		var rf ref
		var ok bool
		switch row.EntityType {
		case audit.EntityInvoice:
			rf, ok = invoices[row.EntityID]
		case audit.EntityGRN:
			rf, ok = grns[row.EntityID]
		}
		if ok {
			v.Entity, v.Link = rf.label, rf.link
		}
		out = append(out, v)
	}
	return out, nil
}
