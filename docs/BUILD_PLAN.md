# BUILD PLAN

Build in this order. After each phase run `go build ./... && go vet ./... && go test ./...` and tick the boxes. Do not start a phase until the previous one passes. Rules live in `docs/SPEC.md`; layout and conventions in `docs/ARCHITECTURE.md`.

## Phase 0 — Scaffold
- [x] `go mod init invoice-triage`; add chi, pgx/v5, shopspring/decimal
- [x] Create the directory layout from ARCHITECTURE.md (empty packages compile)
- [x] `config` package with env-overridable constants
- [x] `.gitignore` (binaries, `.env`)

## Phase 1 — Database
- [x] `db/schema.sql` copied verbatim from SPEC §2
- [x] `docker-compose.yml`: postgres:16 with healthcheck, schema mounted into `/docker-entrypoint-initdb.d/`
- [x] `internal/db`: pool, `WaitForDB`, `ApplySchemaIfMissing` (checks for `supplier` table)
- [x] Verify: schema loads on a fresh volume; second `up` does not fail; `UPDATE audit_event …` raises `audit_event is append-only`

## Phase 2 — Formatting and matching engine
- [x] `format`: Indian digit grouping, ₹ prefix, no paise on whole amounts, date as `12 Dec 2026`
- [x] `matching`: `Snapshot`, `Result`, single `Evaluate` function with four early returns in the fixed order
- [x] Headline templates for the four reasons, producing the exact seed sentences from SPEC §3
- [x] Unit tests for format and matching (Phase 7 list) — write them now, they drive this phase

## Phase 3 — Persistence and actions
- [x] `audit`: `Write`, list-by-invoice, list-all
- [x] `persist`: load snapshot, save result (exception insert only if none open, invoice status, `match.recorded` audit)
- [x] `actions`: the four actions per SPEC §4, each in one transaction, `FOR UPDATE` on the open exception, 422 on wrong `expected_reason_code`, 409 on resolved, one `action.*` audit row
- [x] `VOID_DUPLICATE_GRN` re-matches in the same transaction

## Phase 4 — Webhook and idempotency
- [x] `webhook/hash.go`: canonical JSON + sha256, one function
- [x] Validation per SPEC §5 (422 naming the field); server-side subtotal/total/due_date
- [x] Idempotency in the exact order: replay → 409 on reused id → duplicate business key → insert and match
- [x] `grn.posted` re-matches all currently blocked invoices on that PO
- [x] Every response carries `actions_taken`

## Phase 5 — Seed
- [x] `cmd/seed` + `internal/seed`: suppliers, POs, GRNs, invoices, `processed_event` rows exactly per SPEC §7
- [x] Seed goes through the same validation/match code paths where practical; at minimum uses the shared hash function
- [x] Prints `invoice_number | expected | actual | PASS/FAIL`, exits non-zero on any FAIL
- [x] `--if-empty` flag
- [x] Verify the printed headline numbers: 4 blocked, ₹5,87,640, 2 matched

## Phase 6 — Screens
- [x] `web/templates` + `static/app.css`, embedded with `go:embed`
- [x] `GET /` with reason chips and the summary line
- [x] `GET /exceptions/{id}` in the exact order from SPEC §6, with the action form
- [x] `GET /invoices`, `GET /audit`, `GET /healthz`
- [x] Check at 390px width: no horizontal page scroll; queue stacks; evidence table scrolls inside its own box
- [x] No `<script>` tag anywhere

## Phase 7 — Tests
`internal/matching` (no DB):
- [x] each of the six seed scenarios yields its expected reason, including both matches
- [x] a line received at exactly the ordered quantity is not a duplicate
- [x] two GRNs with different delivery notes are never `DUPLICATE_RECEIPT`, even when total received exceeds ordered
- [x] 0.4% price difference on a ₹4,600 line is tolerated; 0.6% is not
- [x] precedence: partially received and price mismatched → `PARTIAL_RECEIPT`
- [x] no receipts at all → `PARTIAL_RECEIPT`

`internal/webhook` and actions (seeded DB, `TEST_DATABASE_URL`):
- [x] replaying `evt-inv-1002` returns duplicate; counts of invoice, exception, goods_receipt unchanged
- [x] same event id with mutated payload → 409
- [x] same invoice number with a fresh event id → `duplicate_business_key`, nothing inserted
- [x] resolving an already-resolved exception → 409; wrong `expected_reason_code` → 422
- [x] every action writes exactly one `action.*` audit row

## Phase 8 — Container, README, demo script
- [x] `Dockerfile` (multi-stage) and `docker-entrypoint.sh` per ARCHITECTURE.md
- [x] `docker compose up` on a clean checkout → http://localhost:8000 with seeded data, no manual step
- [x] `scripts/events/invoice-1002.json` and `scripts/demo.sh` (under forty lines) per `docs/DEMO_SCRIPT.md`
- [x] `README.md`, written last: what it is, the three-document model in four lines, `docker compose up`, URL, how to reset the seed, table of the six seed invoices with reasons, a "Decisions" section for choices made where the spec was silent, and the over-receipt limitation. State in the first paragraph that matching is deterministic rules and no model or AI makes or suggests a payment decision.

## Phase 9 — Final verification
- [x] Walk every item in `docs/ACCEPTANCE.md` by running the app; record any deviation in the README "Decisions" section
- [x] `docs/decisions.md` is up to date and the README "Decisions" section matches it

## Ongoing (every phase)
- [x] Any dependency, schema, rule, tolerance or spec deviation from this phase has an entry in `docs/decisions.md`
