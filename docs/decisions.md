# Decisions log

Running notes on why things are the way they are. Newest at the bottom. One short entry per decision.

**How to use it:** add an entry whenever you pick a dependency, change the schema or a rule, or choose something where `SPEC.md` was silent. Don't rewrite old entries. If you change your mind, add a new entry that says so and mark the old one `(replaced by #N)`.

Format: `## N. Title` then a few lines: what, why, and anything it costs.

---

## 1. Go + chi + html/template instead of Python
The original brief said Python/FastAPI/Jinja. I'm building it in Go instead. One static binary, quick `docker compose up`. Costs: more verbose than Python, so keep the code tight.

## 2. pgx and plain SQL, no ORM, no migrations tool
The schema is one file (`db/schema.sql`) and there are only a few queries. Hand-written SQL is easy to read here. Costs: have to handle `numeric` scanning myself (see #3).

## 3. Decimals for money and quantities, never float
Price tolerance is 0.5% / one paisa and approved amounts use pro-rata tax, so float rounding would bite. Postgres `numeric`, `shopspring/decimal` in Go, pass to the DB as strings with `::numeric`.

## 4. Rules only, no AI in the app
The pitch is that the value is in the triage, not in clever matching. Headlines are fixed templates with real numbers. README says so in the first paragraph. (This is about the app code, not the tools I use to build it.)

## 5. One reason per invoice, fixed order
Order: duplicate receipt, late receipt, partial receipt, price mismatch. First true one wins, early return each. A DB constraint ties each reason to exactly one action. Costs: a second problem stays hidden until the first is fixed and the invoice is re-matched. Changing the order or adding a reason means a new entry here.

## 6. Audit table is append-only via a trigger
A `BEFORE UPDATE OR DELETE` trigger raises an error. Corrections are new rows. Note: `TRUNCATE` doesn't fire row triggers, so the seed command can still reset everything.

## 7. Webhook idempotency, in this order
1. Same event id and same payload hash: 200 `duplicate`, `actions_taken: 0`, one `webhook.replayed_ignored` audit row.
2. Same event id, different hash: 409.
3. Invoice/GRN number already exists under a new event id: 200 `duplicate_business_key`.
4. Otherwise insert and match in one transaction.

The seed and the webhook share one hash function so the seeded events are real replays. `scripts/events/invoice-1002.json` has to match the seeded payload byte for byte.

## 8. No JavaScript
Server-rendered pages. Filters are query-string links, actions are plain form POSTs that redirect back (303). A stale page that posts the wrong action gets a 422 from the `expected_reason_code` check.

## 9. Seed is its own command
`go run ./cmd/seed` wipes and reseeds. With `--if-empty` it applies the schema if missing and seeds only when there's no data. The container entrypoint runs `/seed --if-empty` then `/server`, so restarts keep data. Reset the demo with `docker compose run --rm app /seed`.

## 10. Spec gaps I filled
- Re-running a match on a blocked invoice only inserts an exception if none is open. Otherwise it leaves the existing one alone.
- `PART_APPROVE`: there's no approved-quantity column, so I compute `min(invoiced, received)` per line at action time and store only `approved_amount` (subtotal plus pro-rata tax) and the backorder rows. For INV-1004: 480 x 85 = 40,800 + 18% = 48,144.00.
- "Four routes plus a health check" means the four screens plus `/healthz`. The action POST and the webhook are extra endpoints the spec also needs.
- The action POST is a form to `/exceptions/{invoice_id}/action` with `expected_reason_code`.

## 11. Dependency versions pinned for Go 1.23
The Dockerfile builds on `golang:1.23`. Latest chi (v5.5.0) and the newest x/text need Go 1.24+, which would force `go.mod` above 1.23. Pinned chi v5.2.1, pgx v5.7.2, x/text v0.21.0, decimal v1.6.0; `go.mod` says `go 1.23`. Costs: not the newest releases. Revisit if the build image moves up.

## 12. Config tolerances are decimals
`config.Load()` returns the tolerances as `decimal.Decimal` (and `QtyTolerance` too) so no float touches a comparison. Env names: `PRICE_TOL_ABS`, `PRICE_TOL_PCT`, `LATE_RECEIPT_GRACE_DAYS`, `QTY_TOLERANCE`, `DATABASE_URL`, `PORT`. The actor `analyst@demo` is a constant, not env-overridable. Spec said "package constants/vars overridable by environment variables" and `matching` must not import the repo, so the caller passes these values into `matching` (Phase 2).

## 13. Compose db settings
The `db` service uses user/password `postgres`/`postgres`, database `invoice_triage`, matching the `DATABASE_URL` default in config. It publishes port 5432 to the host so `go run ./cmd/seed` and the DB tests can reach it. Demo credentials only. Costs: fails to start if something else already holds 5432.

## 14. ApplySchemaIfMissing takes the SQL text
`db.ApplySchemaIfMissing(ctx, pool, schemaSQL)` takes the schema as a string and returns whether it applied. The caller reads `db/schema.sql` (the container image ships it). It checks `to_regclass('public.supplier')`, as the spec says.

## 15. `matching` imports `format`
ARCHITECTURE says `matching` imports only `decimal`, but also that it owns the headline templates using `format`. `Evaluate` has to return the finished headline, so it imports `format`, which is pure string formatting. Still no DB, I/O, clock or logging in `matching`. Tolerances come in as a `matching.Config` argument.

## 16. Spec gaps in the rules
- **Duplicate:** keep the earliest posted GRN on the shared delivery note, void the latest ("later of the two"). Ties on date break by GRN number. If several notes are shared, the earliest-received one is used.
- **Several offending lines:** the headline names the first offending line. Evidence lists all offending lines (short lines for partial, mismatched lines for price).
- **Price below PO:** a mismatch in either direction. The headline says "too little" instead of "too much" when the invoice is under the PO price. Zero PO price: the percentage test is treated as exceeded.
- **Partial headline:** "X of Y" uses received and invoiced, and "bills all Y" uses the invoiced quantity. For the seed this equals the spec sentence.
- **Late receipt:** no posted receipts means no late check; the invoice falls through to partial.
- **Dates:** printed without a leading zero ("2 Jan 2027"); the spec's examples only show two-digit days.
- **Evidence JSON:** dates are ISO strings, decimals are quoted strings.

## 17. A match result closes a leftover open exception
SPEC §3 says a re-match leaves an existing open exception alone, which I follow when the result is still blocked. But if a re-match comes back `matched` (for example a late GRN completes a partial receipt) and the exception stayed open, the invoice would be `matched` with an open exception in the queue. So a `matched` result closes any open exception with `resolved_by = 'system'`. Limit: if an invoice is still blocked but for a different reason than the open exception, the old exception stays until someone acts on it.

## 18. Action audit entities and drift check
- `action.void_duplicate_grn` is recorded on the GRN (as the spec says). The other three are recorded on the invoice. The invoice trail also pulls in audit rows for the GRNs on its PO, so the void shows there.
- Each action re-evaluates the live documents and returns 409 if the same reason no longer applies. It uses the live evidence (which GRN to void, the new due date, the variance) rather than the stored copy.
- `PART_APPROVE` pro-rata tax is `tax * approved_subtotal / subtotal`, rounded to 2 places. Each `match.recorded` audit row stores the previous status in `before` and the headline in `note`.
- 404 is returned when an invoice has never had an exception.

## 19. Webhook details the spec left open
- **Order inside a request:** replay check (1, 2), then the business-key check (3), then validation, then insert. A bad payload for a document that already exists is therefore a `duplicate_business_key`, not a 422. Replays are cheap and never need re-validating.
- **`actions_taken`:** the number of match runs the event caused. `invoice.created` = 1, `grn.posted` = the number of blocked invoices it re-matched (can be 0), every duplicate, conflict and rejection = 0.
- **Computed amounts:** each line amount is `qty * unit_price` rounded to 2 places; `subtotal` is their sum; `total = subtotal + tax_amount`. A client `subtotal`/`total` within 0.01 is accepted and ignored. `tax_amount` is required. The invoice currency is copied from the PO.
- **Extra 422 checks** that keep DB constraint errors from becoming 500s: missing `invoice_number`, `grn_number`, `delivery_note_no`, `tax_amount`, bad dates, no lines, non-positive quantity, duplicate or non-positive `line_no`. Malformed JSON is 400. Missing `X-Event-Id` is 422 naming the header.
- **Business-key duplicates** do not write a `processed_event` row, so a replay of that event id gets the same `duplicate_business_key` answer.
- **Audit for webhook events** is recorded on the existing invoice or GRN. Concurrent requests with the same event id are safe: the loser hits the unique key, retries once and returns `duplicate`.
- **Hash:** sha256 of the body re-encoded with sorted keys and no whitespace; numbers keep the text they were sent with (`2.5` and `2.50` are different payloads).
- `Handler.Ingest(ctx, eventID, body)` is public so the seed can load documents through the same code path (Phase 5).

## 20. Seed goes through the webhook path
Suppliers, POs and PO lines are inserted directly (there is no webhook for them). All 7 GRNs and 6 invoices are posted through `webhook.Handler.Ingest` with the event ids from the spec, so `processed_event` hashes are real and the match runs through the normal code. Totals and due dates come out of the server-side calculation and agree with the spec table. Event bodies are built with `json.Number` so numbers keep their text (`38.00`).

`scripts/events/invoice-1002.json` is pretty-printed. The hash is of the canonical JSON, so layout and key order don't matter; `internal/seed/seed_test.go` fails if the file ever hashes differently from the seeded event. (This relaxes "byte for byte" in DEMO_SCRIPT to "same canonical JSON".)

## 21. Seed command details
`cmd/seed` waits for the DB, applies `db/schema.sql` if the `supplier` table is missing (path from `SCHEMA_PATH`, default `db/schema.sql`), then seeds. `--if-empty` means "no rows in `supplier`". The summary line `4 blocked, ₹5,87,640 at stake, 2 matched` is printed under the table. Exit code is 1 on any FAIL or ingest error.

## 22. Screen details the spec left open
- **Button wording:** `Void GRN-1042 and re-match`, `Approve, due 11 Jan 2027` and `Approve 480 of 1,200, open backorder for 720` are built from the stored evidence. The dispute button drops a trailing " Pvt Ltd" from the supplier name so it reads `Dispute ₹15,000 with Sundar Metals` as in the spec. The spec only gives the consequence line for the void action; I wrote the other three in the same plain style (what gets set, what is approved). The part-approve amounts come from `actions.ApprovalFor`, the same function the action uses, so the screen cannot disagree with the code.
- **Detail page for resolved invoices:** it still shows the last exception's headline and evidence, marked "resolved", with no button and a "Resolved by … on …" line. An invoice that never had an exception (INV-1001, INV-1006) gets a 404 and is not linked from the invoices or audit pages.
- **Two small additions the demo needs:** approved and disputed amounts appear in the header row when set, and a Backorders table appears under the GRN rows when there are any (the demo says "the backorder row appears").
- **Queue summary:** counts open exceptions and invoices with status `matched`, so after INV-1002 is voided and re-matched it reads `3 blocked, … 3 matched`. "Days open" is whole calendar days since the exception was created. An unknown `?reason=` value shows the unfiltered queue.
- **Action POST errors** (404, 409, 422) are plain-text responses carrying the message; success is a 303 back to the detail page.
- **Audit:** `before`/`after` JSON longer than 90 characters is folded into a `<details>` element (no JavaScript). Times are shown in UTC.
- **Checked at 390px** in headless Chrome: no horizontal page scroll on any page, the queue stacks, evidence/GRN/audit tables scroll inside their own box.

## 23. Database tests
`internal/webhook/idempotency_test.go` (external `webhook_test` package, because `seed` imports `webhook`) and `internal/actions/actions_test.go` run against the compose Postgres when `TEST_DATABASE_URL` is set, and skip with a message when it isn't. Each test reseeds first, so they are repeatable and order-independent. They TRUNCATE the database, so point the variable at the demo database only: `TEST_DATABASE_URL=postgres://postgres:postgres@localhost:5432/invoice_triage?sslmode=disable go test ./...`.

`go test ./...` runs packages in parallel and both DB packages reseed, so each test takes a Postgres session advisory lock from reseed until cleanup. No `-p 1` needed. Besides the five Phase 7 cases the tests also assert the acceptance outcomes (INV-1002 matched with GRN-1042 void, INV-1003 due 2027-01-11, INV-1004 approved 48,144.00 with backorder 720, INV-1005 disputed 15,000.00 with nothing approved), that a 422 writes nothing, and that the demo file `invoice-1002.json` is a real replay of `evt-inv-1002`. Tests leave the DB in a post-action state; `go run ./cmd/seed` restores the demo.

## 24. Container and demo script details
- The entrypoint always runs `/seed --if-empty` and then `exec`s its arguments, or `/server` when there are none. So `docker compose run --rm app /seed` does a harmless no-op seed and then the full reseed.
- The app image is `alpine:3.20` with `/server`, `/seed` and `db/schema.sql` (found through `SCHEMA_PATH=/db/schema.sql`). The app service has no healthcheck of its own, so `docker compose up --wait` only waits for it to be running.
- `scripts/demo.sh` is 24 lines. It pauses for Enter at each beat only when run in a terminal, so it can also be piped. Its two replay calls use `X-Event-Id: evt-inv-1002` and `scripts/events/invoice-1002.json`; both answer `duplicate` even right after a fresh seed, because the seeded invoice event is the same one.
- README "Decisions" is a grouped summary of this file and should be kept in step with it (Phase 9 checks that).

## 25. Compose is safe for a public server
For a Lightsail deploy the same `docker-compose.yml` is used. Two changes: the database port is published as `127.0.0.1:5432:5432` (the host can still reach it for the seed and tests, the internet cannot), and both services have `restart: unless-stopped` so the demo comes back after a reboot. Replaces the open `5432:5432` mapping from #13. The README gains a "Put it on a server (AWS Lightsail)" section; I have not run those steps on AWS. No new files, no Terraform or CI (out of scope).
