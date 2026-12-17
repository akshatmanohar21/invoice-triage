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
