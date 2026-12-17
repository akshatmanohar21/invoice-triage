# SPEC — Why is this invoice blocked?

Source of truth for behaviour. Where this document gives exact SQL, exact strings, exact numbers or exact rules, use them verbatim.

## 1. What the demo proves

Three-way matching compares a purchase order, a goods receipt note (GRN) and a supplier invoice, and releases payment only when all three agree. Most invoices match. The minority that do not eat almost all of the AP team's time, because a person has to work out what disagrees and decide what to do.

The product is the triage: one screen per blocked invoice showing **one reason** in plain language, the **evidence** that proves it, **exactly one action** that resolves it, and an **audit line** for every decision. A reviewer opens a blocked invoice, understands it in under ten seconds, takes one action, and sees the record of what they did.

### Problem in the buyer's words

An invoice arrives and the automated match fails. Nobody sees it until someone runs a report. That person opens the ERP, the GRN log and an Excel tracker, works out whether quantity, price or receipt is the problem, emails the supplier or warehouse, waits, and rekeys the answer. The invoice ages, the payment run slips, and nothing records why. When an auditor asks who approved a payment and why, the answer is a forwarded email.

The demo replaces that with: a queue of every blocked invoice with the amount at stake; a detail screen stating the single reason with the numbers behind it; a single button whose consequence is written on it; and an append-only audit trail.

## 2. Database

`db/schema.sql`, exactly. Mounted into Postgres at `/docker-entrypoint-initdb.d/`. The app startup also applies it only when the `supplier` table is missing. A second `docker compose up` must not fail on existing tables.

```sql
CREATE TABLE supplier (
  id         bigserial PRIMARY KEY,
  name       text NOT NULL,
  code       text NOT NULL UNIQUE,
  terms_days int  NOT NULL DEFAULT 30
);

CREATE TABLE purchase_order (
  id          bigserial PRIMARY KEY,
  po_number   text NOT NULL UNIQUE,
  supplier_id bigint NOT NULL REFERENCES supplier(id),
  currency    char(3) NOT NULL DEFAULT 'INR'
);

CREATE TABLE purchase_order_line (
  id          bigserial PRIMARY KEY,
  po_id       bigint NOT NULL REFERENCES purchase_order(id),
  line_no     int NOT NULL,
  description text NOT NULL,
  uom         text NOT NULL DEFAULT 'unit',
  qty_ordered numeric(14,3) NOT NULL CHECK (qty_ordered > 0),
  unit_price  numeric(14,2) NOT NULL CHECK (unit_price >= 0),
  UNIQUE (po_id, line_no)
);

CREATE TABLE goods_receipt (
  id               bigserial PRIMARY KEY,
  grn_number       text NOT NULL UNIQUE,
  po_id            bigint NOT NULL REFERENCES purchase_order(id),
  delivery_note_no text NOT NULL,
  received_at      date NOT NULL,
  status           text NOT NULL DEFAULT 'posted' CHECK (status IN ('posted','void')),
  source_event_id  text NOT NULL
);

CREATE TABLE goods_receipt_line (
  id           bigserial PRIMARY KEY,
  grn_id       bigint NOT NULL REFERENCES goods_receipt(id),
  po_line_id   bigint NOT NULL REFERENCES purchase_order_line(id),
  qty_received numeric(14,3) NOT NULL CHECK (qty_received > 0)
);

CREATE TABLE invoice (
  id               bigserial PRIMARY KEY,
  invoice_number   text NOT NULL UNIQUE,
  supplier_id      bigint NOT NULL REFERENCES supplier(id),
  po_number        text NOT NULL,
  invoice_date     date NOT NULL,
  due_date         date NOT NULL,
  currency         char(3) NOT NULL DEFAULT 'INR',
  subtotal         numeric(14,2) NOT NULL,
  tax_amount       numeric(14,2) NOT NULL,
  total            numeric(14,2) NOT NULL,
  approved_amount  numeric(14,2),
  dispute_amount   numeric(14,2),
  status           text NOT NULL DEFAULT 'received'
                   CHECK (status IN ('received','matched','blocked','resolved','disputed')),
  source_event_id  text NOT NULL
);

CREATE TABLE invoice_line (
  id           bigserial PRIMARY KEY,
  invoice_id   bigint NOT NULL REFERENCES invoice(id),
  line_no      int NOT NULL,
  po_line_id   bigint NOT NULL REFERENCES purchase_order_line(id),
  qty_invoiced numeric(14,3) NOT NULL CHECK (qty_invoiced > 0),
  unit_price   numeric(14,2) NOT NULL,
  amount       numeric(14,2) NOT NULL,
  UNIQUE (invoice_id, line_no)
);

CREATE TABLE exception (
  id              bigserial PRIMARY KEY,
  invoice_id      bigint NOT NULL REFERENCES invoice(id),
  reason_code     text NOT NULL
                  CHECK (reason_code IN ('DUPLICATE_RECEIPT','LATE_RECEIPT','PARTIAL_RECEIPT','PRICE_MISMATCH')),
  next_action     text NOT NULL,
  headline        text NOT NULL,
  evidence        jsonb NOT NULL,
  amount_at_stake numeric(14,2) NOT NULL,
  status          text NOT NULL DEFAULT 'open' CHECK (status IN ('open','resolved')),
  created_at      timestamptz NOT NULL DEFAULT now(),
  resolved_at     timestamptz,
  resolved_by     text,
  CONSTRAINT one_action_per_reason CHECK (
    (reason_code = 'DUPLICATE_RECEIPT' AND next_action = 'VOID_DUPLICATE_GRN') OR
    (reason_code = 'LATE_RECEIPT'      AND next_action = 'RESET_DUE_DATE')     OR
    (reason_code = 'PARTIAL_RECEIPT'   AND next_action = 'PART_APPROVE')       OR
    (reason_code = 'PRICE_MISMATCH'    AND next_action = 'DISPUTE_PRICE')
  )
);

CREATE UNIQUE INDEX one_open_exception_per_invoice
  ON exception (invoice_id) WHERE status = 'open';

CREATE TABLE backorder (
  id          bigserial PRIMARY KEY,
  po_line_id  bigint NOT NULL REFERENCES purchase_order_line(id),
  invoice_id  bigint NOT NULL REFERENCES invoice(id),
  qty_open    numeric(14,3) NOT NULL CHECK (qty_open > 0),
  note        text NOT NULL,
  created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE audit_event (
  id          bigserial PRIMARY KEY,
  entity_type text NOT NULL,
  entity_id   bigint NOT NULL,
  actor       text NOT NULL,
  action      text NOT NULL,
  reason_code text,
  note        text,
  before      jsonb,
  after       jsonb,
  created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE processed_event (
  event_id     text PRIMARY KEY,
  event_type   text NOT NULL,
  payload_hash text NOT NULL,
  received_at  timestamptz NOT NULL DEFAULT now()
);

CREATE OR REPLACE FUNCTION audit_event_is_append_only() RETURNS trigger AS $$
BEGIN
  RAISE EXCEPTION 'audit_event is append-only';
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER audit_event_no_update BEFORE UPDATE OR DELETE ON audit_event
  FOR EACH ROW EXECUTE FUNCTION audit_event_is_append_only();
```

The trigger matters: the audit trail must be physically impossible to rewrite. Keep it.

Note: dates are `date` columns, except `created_at`-style columns.

## 3. Matching engine (`internal/matching`)

Pure functions. No database calls inside the rules. Take a snapshot (invoice, its PO lines, its posted and void receipts), return a result. The caller loads the snapshot and persists the result.

Configuration, as package constants/vars overridable by environment variables:

```
PriceTolAbs          = 0.01    // ignore differences of one paisa
PriceTolPct          = 0.005   // and differences under 0.5%
LateReceiptGraceDays = 7
QtyTolerance         = 0       // units are exact in this demo
```

A price difference is a mismatch only when it exceeds **both** the absolute and the percentage tolerance.

Per invoice line compute:

- `ordered` = `purchase_order_line.qty_ordered`
- `received` = sum of `goods_receipt_line.qty_received` for that PO line, counting only GRNs with `status = 'posted'`
- `invoiced` = `invoice_line.qty_invoiced`
- `price_delta` = `invoice_line.unit_price - purchase_order_line.unit_price`
- `price_pct` = `price_delta / purchase_order_line.unit_price`
- `qty_short` = `invoiced - received`

Evaluate these four checks **in this fixed order and take the first that is true**. Exactly one reason per invoice, always.

1. **DUPLICATE_RECEIPT** — some PO line on this invoice has `received > ordered`, **and** at least two posted GRNs on that PO share the same `delivery_note_no`. The second GRN for an already-receipted delivery note is a double receipt. Evidence: the PO line, ordered qty, received qty, and every GRN on that PO with number, delivery note, date and quantity.
2. **LATE_RECEIPT** — `(latest posted receipt date on the PO - invoice_date)` in days `> LateReceiptGraceDays`, and no duplicate condition fired. Evidence: invoice date, receipt date, the day gap, invoice due date, and the due date recomputed from the receipt date.
3. **PARTIAL_RECEIPT** — any line has `qty_short > QtyTolerance`, and no duplicate condition fired. Includes nothing receipted at all (`received = 0`). Evidence per line: ordered, received, invoiced, short.
4. **PRICE_MISMATCH** — any line has `abs(price_delta) > PriceTolAbs` **and** `abs(price_pct) > PriceTolPct`. Evidence per line: PO unit price, invoice unit price, delta per unit, extended variance.

If none is true, the invoice is **matched**.

Write the rules as a single function with an explicit early return per check, in that order, so precedence is visible. Do not compute secondary findings.

### Headlines (templates, real numbers, never placeholders)

Numbers use Indian digit grouping, no paise when the amount is whole.

- DUPLICATE_RECEIPT: `Invoice INV-1002 bills 500 units of Corrugated box 5-ply. GRN-1039 and GRN-1042 both record delivery note DN-771, so 1,000 units were receipted against a PO for 500.`
- LATE_RECEIPT: `Goods for PO-1043 arrived on 12 Dec 2026, 11 days after the invoice date and past the 7-day window. The payment clock should start at receipt, not at billing.`
- PARTIAL_RECEIPT: `480 of 1,200 units of Steel fastener M8 have been receipted. 720 are still missing, and the invoice bills all 1,200.`
- PRICE_MISMATCH: `Aluminium sheet 2mm is invoiced at ₹4,850 against a PO price of ₹4,600, ₹250 a unit, ₹15,000 too much on 60 units.`

### Persistence of a match result

- Blocked: insert one `exception` row (respect the partial unique index), set `invoice.status = 'blocked'`, `amount_at_stake = invoice.total`, write one audit event `match.recorded` with the reason code, the evidence, actor `system`.
- Matched: set `invoice.status = 'matched'`, write `match.recorded` with `reason_code = null`.
- Re-running the match on a blocked invoice inserts a new exception **only if there is no open exception**; otherwise it leaves the existing one alone and closes nothing.

## 4. The four actions (`internal/actions`)

Each action is one function, one database transaction, one audit event, callable only for its own reason code. The UI shows one button per blocked invoice labelled with the action's verb, and one line under it stating the consequence in the same words the code will do.

**VOID_DUPLICATE_GRN** (from DUPLICATE_RECEIPT)
Sets the later of the two GRNs sharing the delivery note to `status = 'void'`. Records which GRN was voided and which was kept. Re-runs the match for the invoice in the same transaction. Closes the exception; the invoice becomes whatever the re-match returns (normally `matched`).
Button: `Void GRN-1042 and re-match`. Consequence line: `Voids GRN-1042, then re-runs the match. No other change.`
Audit: `action.void_duplicate_grn` on the GRN, plus the re-match's own `match.recorded`.

**RESET_DUE_DATE** (from LATE_RECEIPT)
Sets `invoice.due_date = latest posted receipt date + supplier.terms_days`, sets `approved_amount = invoice.total`, closes the exception, sets invoice to `resolved`.
Button: `Approve, due 11 Jan 2027`.
Audit: `action.reset_due_date` with `before = {due_date}` and `after = {due_date, approved_amount}`.

**PART_APPROVE** (from PARTIAL_RECEIPT)
Approves only what arrived. For each invoice line, approved quantity = `min(invoiced, received)`; approved amount = `qty * unit_price`; tax pro rata of the approved subtotal. Set `approved_amount` to the result, close the exception, set invoice `resolved`. Insert one `backorder` row per short line with `qty_open = invoiced - received` and a note naming the PO line. (There is no approved-quantity column; compute it, store only `approved_amount`.)
Button: `Approve 480 of 1,200, open backorder for 720`.
Audit: `action.part_approve` with `before = {total}`, `after = {approved_amount, backorder_qty}`.

**DISPUTE_PRICE** (from PRICE_MISMATCH)
Sets `invoice.dispute_amount = sum(abs(price_delta) * qty_invoiced)` over the offending lines, closes the exception, sets invoice `disputed`. Pays nothing.
Button: `Dispute ₹15,000 with Sundar Metals`.
Audit: `action.dispute_price` with per-line variance in `after`.

### Rules for all four

- The POST body must carry `expected_reason_code`. If it does not match the open exception, return **422** with the allowed action named. This stops a stale page firing the wrong action.
- If the exception is already resolved, return **409**.
- `resolved_by` is the constant `analyst@demo`. No login, no user table.
- Every action writes exactly one `action.*` audit event with actor, before and after. Never update or delete audit rows.

## 5. Webhook ingest and idempotency

`POST /webhooks/erp`. Headers: `X-Event-Id` (required, opaque), `Content-Type: application/json`.

Body: `{"event_type": "invoice.created" | "grn.posted", "occurred_at": "...", "payload": { ... }}`

`invoice.created` payload: `invoice_number, supplier_code, po_number, invoice_date, tax_amount, lines: [{line_no, po_line_no, qty, unit_price}]`, optional `subtotal` and `total`.

`grn.posted` payload: `grn_number, po_number, delivery_note_no, received_at, lines: [{po_line_no, qty_received}]`.

### Validation (before anything is written) — reject 422 with a JSON body naming the field when:

- a `po_line_no` does not resolve to a line on that PO, or the PO does not exist, or the supplier code does not exist;
- `subtotal` is present and differs from `sum(qty * unit_price)` by more than 0.01;
- `total` is present and differs from `subtotal + tax_amount` by more than 0.01.

Compute `subtotal`, `total` and `due_date` (`invoice_date + supplier.terms_days`) server side and store them. Client totals are only checked, never trusted.

### Idempotency, in this order

1. `X-Event-Id` already in `processed_event` with the same `payload_hash` (sha256 of the canonical JSON body): write one audit event `webhook.replayed_ignored`, return `200 {"status":"duplicate","event_id":"...","actions_taken":0}`. No invoice, GRN, exception or status changes.
2. Known id with a different `payload_hash`: return `409 {"error":"event_id_reused_with_different_payload"}`.
3. Business key (`invoice_number` or `grn_number`) already exists under a different event id: write `webhook.ignored_duplicate_business_key`, return `200 {"status":"duplicate_business_key","actions_taken":0}`.
4. Otherwise insert `processed_event`, insert the document, and run the match for the affected invoice in the same transaction. `grn.posted` re-matches every invoice on that PO that is currently blocked. Return `201` with the invoice number and the match outcome.

Every response includes `actions_taken` as an integer.

## 6. Screens

Server-rendered `html/template`. No client-side state, **no JavaScript**. Four screens plus a health check.

**`GET /` — exception queue.** One row per open exception: invoice number, supplier, PO, short reason label (Duplicate receipt, Late receipt, Partial receipt, Price mismatch), invoice total, days open. Sorted by amount at stake, highest first. Above the table one line: `4 blocked, ₹5,87,640 at stake, 2 matched`. Reason chips filter via query string (`?reason=PARTIAL_RECEIPT`), no JavaScript. Each row links to its detail page.

**`GET /exceptions/{invoice_id}` — detail screen, the heart of the demo.** Top to bottom:

1. Invoice number, supplier name, PO number, invoice date, due date, total, status.
2. The headline sentence, set large, on its own.
3. Evidence table: one row per line, columns Ordered, Received, Invoiced, PO price, Invoice price, Variance. Below it the GRN rows for the PO: GRN number, delivery note, date, quantity, status — so a duplicate is visible as two rows with the same delivery note.
4. The single action: one primary button with its label, and one line beneath in secondary text stating the consequence exactly.
5. Audit trail for this invoice and its exception, newest first: timestamp, actor, action, reason code, note, before/after in compact form.
6. Footer line: `Everything needed to decide is on this screen.`

**`GET /invoices`** — every invoice with status (matched and resolved next to blocked).

**`GET /audit`** — global audit trail, newest first, with a link to each entity.

**`GET /healthz`** — `{"ok": true}` after a `SELECT 1`.

**Styling:** one CSS file, system font stack, white surface, hairline table, a single accent colour for the primary button, red only for the reason label on a blocked invoice. Readable at 390px: the queue table becomes stacked rows; the evidence table scrolls horizontally inside its own box. No gradients, no shadows beyond one on the button, no animation, no horizontal page scroll.

## 7. Seed data (`cmd/seed`)

`go run ./cmd/seed` truncates every table, reloads the data below, runs the match for every invoice, and prints a table `invoice_number | expected reason | actual reason | PASS/FAIL`. It exits non-zero if any row fails. A `--if-empty` flag makes it a no-op when data already exists; the container entrypoint uses it so the app is never empty and restarts do not wipe state.

Suppliers: `SUNDAR` Sundar Metals Pvt Ltd, terms 30; `KAVERI` Kaveri Packaging, terms 45; `NILA` Nila Components, terms 30.

| PO | Supplier | Line | Qty | Unit price | GRN | Delivery note | Received | Date |
|---|---|---|---|---|---|---|---|---|
| PO-1041 | SUNDAR | MS bracket 40mm | 200 | 450.00 | GRN-1031 | DN-701 | 200 | 2026-11-20 |
| PO-1042 | KAVERI | Corrugated box 5-ply | 500 | 38.00 | GRN-1039 | DN-771 | 500 | 2026-12-02 |
| PO-1042 | KAVERI | Corrugated box 5-ply | 500 | 38.00 | GRN-1042 | DN-771 | 500 | 2026-12-05 |
| PO-1043 | SUNDAR | Hydraulic hose 3/4in | 40 | 2,150.00 | GRN-1035 | DN-705 | 40 | 2026-12-12 |
| PO-1044 | NILA | Steel fastener M8 | 1,200 | 85.00 | GRN-1037 | DN-712 | 480 | 2026-12-08 |
| PO-1045 | SUNDAR | Aluminium sheet 2mm | 60 | 4,600.00 | GRN-1038 | DN-718 | 60 | 2026-12-07 |
| PO-1046 | KAVERI | Safety glove pair | 25 | 320.00 | GRN-1040 | DN-780 | 25 | 2026-12-09 |

Invoices, one line each, tax 18% unless stated:

| Invoice | PO | Date | Qty | Unit price | Subtotal | Tax | Total | Due | Expected |
|---|---|---|---|---|---|---|---|---|---|
| INV-1001 | PO-1041 | 2026-11-22 | 200 | 450.00 | 90,000.00 | 16,200.00 | 106,200.00 | 2026-12-22 | matched |
| INV-1002 | PO-1042 | 2026-12-06 | 500 | 38.00 | 19,000.00 | 3,420.00 | 22,420.00 | 2027-01-20 | DUPLICATE_RECEIPT |
| INV-1003 | PO-1043 | 2026-12-01 | 40 | 2,150.00 | 86,000.00 | 15,480.00 | 101,480.00 | 2026-12-31 | LATE_RECEIPT |
| INV-1004 | PO-1044 | 2026-12-09 | 1,200 | 85.00 | 102,000.00 | 18,360.00 | 120,360.00 | 2027-01-08 | PARTIAL_RECEIPT |
| INV-1005 | PO-1045 | 2026-12-08 | 60 | 4,850.00 | 291,000.00 | 52,380.00 | 343,380.00 | 2027-01-07 | PRICE_MISMATCH |
| INV-1006 | PO-1046 | 2026-12-10 | 25 | 320.00 | 8,000.00 | 1,440.00 | 9,440.00 | 2027-01-24 | matched |

Seed `processed_event` rows with ids `evt-inv-1001` … `evt-inv-1006` and `evt-grn-1031`, `evt-grn-1039`, `evt-grn-1042`, `evt-grn-1035`, `evt-grn-1037`, `evt-grn-1038`, `evt-grn-1040`, using the **same canonical-JSON sha256 hashing function the webhook uses** (share one function), so a replayed document is a genuine replay. Store the seed GRN/invoice `source_event_id` accordingly.

Arithmetic check: the four blocked totals are 22,420 + 101,480 + 120,360 + 343,380 = 587,640, so the queue headline reads `4 blocked, ₹5,87,640 at stake, 2 matched`. If the seed prints anything else, the seed is wrong.

## 8. Out of scope — do not build

- No OCR, PDF parsing or email ingestion. Documents arrive as JSON webhooks only.
- No AI or LLM anywhere: no summarising, suggested reasons, chat, embeddings. If you find yourself writing a prompt, stop.
- No authentication, user table or roles. One hardcoded actor string.
- No payment execution, bank files, payment run or remittance advice.
- No supplier portal, supplier emails, notifications, schedulers, background workers.
- No multi-currency, no tax computation beyond echoing the invoice's tax, no credit/debit notes, no PO amendments.
- No approval chains, thresholds or escalation.
- No charts, dashboards, exports, CSV or reports.
- No migrations framework, ORM, REST API beyond the webhook and the action POSTs.
- No frontend framework, bundler, TypeScript, component library, dark mode, i18n.
- No Kubernetes, CI config, Terraform, observability stack.
- No over-receipt handling beyond the repeated-delivery-note case. Do not add a fifth reason code for genuine over-delivery; note the limit in the README.
- Do not seed more than the six invoices above.

If a requirement seems missing, choose the smaller thing and note the choice in the README.
