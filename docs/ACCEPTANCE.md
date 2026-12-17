# ACCEPTANCE

The build is done when **all** of these hold, checked by running the app (not by reading the code).

## Runtime
- [x] `docker compose up` on a clean checkout serves http://localhost:8000 with six seeded invoices, four blocked and two matched, no manual step.
- [x] A second `docker compose up` succeeds and does not wipe data.
- [x] `go run ./cmd/seed` prints six PASS rows and exits 0.
- [x] `GET /healthz` returns `{"ok": true}`.

## Screens
- [x] The queue shows exactly four rows and the summary line `4 blocked, ₹5,87,640 at stake, 2 matched`, sorted by amount at stake, highest first.
- [x] Reason chips filter via `?reason=…` with no JavaScript.
- [x] INV-1002 detail names GRN-1039 and GRN-1042, both showing delivery note DN-771, and shows received 1,000 against ordered 500.
- [x] INV-1003 detail shows the 11-day gap and offers `Approve, due 11 Jan 2027`.
- [x] INV-1004 detail shows 480 received, 1,200 invoiced, 720 short, and offers only PART_APPROVE.
- [x] INV-1005 detail shows the ₹250 per-unit delta and ₹15,000 variance, and offers only DISPUTE_PRICE.
- [x] Every detail page ends with `Everything needed to decide is on this screen.`
- [x] Every page is readable at 390px wide with no horizontal page scroll.
- [x] No `<script>` element exists in any rendered page.

## Actions
- [x] Each blocked invoice offers exactly one action.
- [x] Posting a different `expected_reason_code` returns 422 and names the allowed action.
- [x] Posting an action for an already-resolved exception returns 409.
- [x] INV-1002's action voids GRN-1042, re-runs the match, leaves the invoice `matched` with a closed exception and at least three audit rows.
- [x] INV-1005's action leaves the invoice `disputed`, `dispute_amount = 15000.00`, nothing approved for payment.
- [x] INV-1004's action sets `approved_amount` to the received-quantity amount plus pro-rata tax (480 × 85 = 40,800.00 + 18% = 48,144.00) and inserts a backorder row of 720.
- [x] INV-1003's action sets `due_date = 2027-01-11`, `approved_amount = 101480.00`, status `resolved`.

## Webhook and idempotency
- [x] Replaying `evt-inv-1002` with the same body returns `{"status":"duplicate","actions_taken":0}`; row counts for invoice, exception, goods_receipt, and audit_event-by-action are unchanged apart from exactly one `webhook.replayed_ignored` row.
- [x] Same event id with a mutated body returns 409 `event_id_reused_with_different_payload`.
- [x] Same invoice number with a fresh event id returns `duplicate_business_key`, `actions_taken: 0`.
- [x] Bad `po_line_no`, unknown PO, unknown supplier, wrong `subtotal` or wrong `total` each return 422 naming the field.

## Integrity
- [x] `UPDATE audit_event …` and `DELETE FROM audit_event …` raise `audit_event is append-only`.
- [x] `go test ./...` passes.
- [x] `go vet ./...` is clean.
- [x] `grep -ri "openai\|anthropic\|llm\|gpt" cmd internal web` returns nothing.
- [x] No `float64` is used for money or quantities (grep for it).
- [x] No personal names or local filesystem paths appear anywhere in the repo.
- [x] README states in the first paragraph that matching is deterministic rules and no AI makes or suggests a payment decision.
