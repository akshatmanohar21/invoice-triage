# Invoice triage: "Why is this invoice blocked?"

A small, runnable accounts-payable demo. Matching is deterministic rules: no model or AI makes or suggests a payment decision, and there is no AI anywhere in the app. The product is not the matching, it is the **triage**: for every blocked invoice, one screen with one plain-language reason, the evidence, exactly one action, and an append-only audit trail.

## The three-document model

- A **purchase order** says what was ordered and at what price.
- A **goods receipt (GRN)** says what actually arrived.
- A **supplier invoice** says what is being billed.
- Payment is released only when all three agree. Most invoices match; the few that don't are what this app is for.

## Run it

```
docker compose up
```

Open <http://localhost:8000>. The schema is applied and six invoices are seeded with no manual step. A second `docker compose up` keeps your data. Port 5432 is published on the host's loopback only (127.0.0.1), so the seed and the tests can reach the database from the host but nothing else can. Both containers restart on their own after a reboot.

Reset the demo to the seed state:

```
docker compose run --rm app /seed
```

The 90-second walkthrough is `scripts/demo.sh` (see `docs/DEMO_SCRIPT.md`).

Without Docker (needs Go 1.23+ and the compose `db` service running):

```
docker compose up -d db
go run ./cmd/seed        # truncates, reseeds, prints six PASS rows
go run ./cmd/server      # http://localhost:8000
```

Tests: `go test ./...`. The database tests need `TEST_DATABASE_URL` and skip with a message without it. They **truncate** that database, so point them at the demo database only:

```
TEST_DATABASE_URL='postgres://postgres:postgres@localhost:5432/invoice_triage?sslmode=disable' go test ./...
```

## Put it on a server (AWS Lightsail)

For a link that stays up whether or not your laptop is on. These steps are not part of the automated checks.

1. **Create the instance.** In Lightsail choose Linux/Unix, OS only, Ubuntu 24.04, and a plan with 2 GB of memory (the image build needs it).
2. **Firewall.** On the instance's Networking tab add a Custom TCP rule for port 8000. Leave SSH (22) as it is and **do not open 5432**. To limit who can open the demo, set the rule's source to your reviewers' IP addresses.
3. **Static IP.** Create a static IP and attach it, so the link survives a reboot.
4. **Install Docker** over SSH: `sudo apt-get update && sudo apt-get install -y docker.io docker-compose-v2 rsync`, then `sudo usermod -aG docker $USER` and log in again.
5. **Copy the project** from your machine, using the Lightsail key pair you downloaded (`chmod 400` it first): `rsync -av --exclude .git -e "ssh -i <key-file>.pem" ./ ubuntu@<static-ip>:invoice-triage/`.
6. **Start it** on the server: `cd invoice-triage && docker compose up -d --build`.
7. **The link** is `http://<static-ip>:8000`. Check `http://<static-ip>:8000/healthz` first.

Reset the demo to the seed state with `docker compose run --rm app /seed` on the server. To ship a change, repeat step 5 and then `docker compose up -d --build`. To stop paying, delete the instance and the static IP.

Things to know: the app has no login, so anyone who can reach the link can click the action buttons and post to `/webhooks/erp`, and a reviewer's clicks change the data until you reset it. It serves plain HTTP; HTTPS needs a domain and a reverse proxy, which this demo does not include.

## The six seed invoices

| Invoice | Reason | What the screen says | The one action |
|---|---|---|---|
| INV-1001 | matched | | |
| INV-1002 | Duplicate receipt | Two GRNs share delivery note DN-771: 1,000 units receipted against a PO for 500 | Void GRN-1042 and re-match |
| INV-1003 | Late receipt | Goods arrived 11 days after the invoice date, past the 7-day window | Approve, due 11 Jan 2027 |
| INV-1004 | Partial receipt | 480 of 1,200 units received, 720 missing | Approve 480 of 1,200, open backorder for 720 |
| INV-1005 | Price mismatch | ₹4,850 invoiced against ₹4,600 on the PO: ₹250 a unit, ₹15,000 too much | Dispute ₹15,000 with Sundar Metals |
| INV-1006 | matched | | |

The queue headline is `4 blocked, ₹5,87,640 at stake, 2 matched`.

## How it works

- **Four checks, fixed order, first one wins:** duplicate receipt, late receipt, partial receipt, price mismatch. Exactly one reason per invoice. `internal/matching` is pure (no database, no I/O, no clock); `persist` loads snapshots and saves results.
- **One reason, one action:** a database constraint ties each reason code to a single action. Each action is one transaction with one audit event. The action POST must carry `expected_reason_code`, so a stale page gets a 422 (wrong reason) or 409 (already resolved).
- **Append-only audit:** `audit_event` has a trigger that rejects `UPDATE` and `DELETE`.
- **Webhook:** `POST /webhooks/erp` with an `X-Event-Id` header takes `invoice.created` and `grn.posted`. A replay of the same event and body is answered `duplicate` and changes nothing; the same id with a different body is a 409; a known invoice or GRN number under a new id is `duplicate_business_key`.
- **Stack:** Go, chi, `html/template`, PostgreSQL 16 via pgx with plain SQL, `shopspring/decimal` for all money and quantities. No JavaScript, no ORM.

## Limitations

- **Over-receipt:** only the repeated-delivery-note case is handled (it is the duplicate-receipt reason). Genuine over-delivery, receiving more than ordered on different delivery notes, is deliberately not handled, and there is no fifth reason code for it.
- One reason at a time: a second problem stays hidden until the first is resolved and the invoice is re-matched.
- No authentication: the actor is the constant `analyst@demo`. No OCR, payments, notifications or multi-currency (see `docs/SPEC.md` section 8).

## Decisions

Choices made where `docs/SPEC.md` was silent or I deviated. The full running log, with reasons, is `docs/decisions.md`.

- **Stack (#1-#4, #8, #11):** Go with chi and `html/template`; plain SQL via pgx; decimals everywhere, never floats; rules only, no AI; no JavaScript (filters are links, actions are plain form posts). Dependency versions are pinned (chi v5.2.1, pgx v5.7.2) so `go.mod` stays at Go 1.23 to match the `golang:1.23` build image.
- **Rules (#5, #15, #16):**
  - `matching` imports `format` for the headline text (pure string formatting); it still has no database, I/O or clock.
  - The earliest GRN on a shared delivery note is kept and the latest is voided.
  - With several offending lines the headline names the first and the evidence lists all.
  - A price below the PO is also a mismatch ("too little").
  - A zero PO price counts as exceeding the percentage tolerance.
  - With no posted receipt the late check is skipped and the invoice is partial.
  - Dates print without a leading zero ("2 Jan 2027").
- **Audit (#6, #18):** the void is audited on the GRN, the other three actions on the invoice. Each action re-checks the live documents and returns 409 if the same reason no longer applies.
- **Webhook (#7, #19):**
  - The business-key check runs before validation.
  - `actions_taken` counts the match runs an event caused.
  - Subtotal, total and due date are always computed on the server, and a client subtotal or total within 0.01 is accepted.
  - Extra 422 checks keep bad input from becoming a 500.
- **Seed (#9, #20, #21):** suppliers, POs and PO lines go in directly; GRNs and invoices go through the webhook code path so the seeded events are real replays. `scripts/events/invoice-1002.json` must hash the same as the seeded event (canonical JSON, not byte for byte); a test enforces it.
- **Spec gaps (#10, #17):**
  - A re-match only inserts an exception if none is open.
  - A `matched` re-match result closes any leftover open exception (`resolved_by = system`).
  - Part-approve computes `min(invoiced, received)` per line and stores only `approved_amount` plus backorder rows.
- **Screens (#22):**
  - The consequence lines for three of the four actions are my wording.
  - The dispute button drops "Pvt Ltd" from the supplier name.
  - The header shows approved and disputed amounts and a Backorders table appears when there are any, because the demo needs them.
  - Invoices that never had an exception (INV-1001, INV-1006) have no detail page.
  - Long audit JSON folds into a `<details>` element.
- **Infra and tests (#12-#14, #23-#25):**
  - Tolerances are env-overridable decimals (`PRICE_TOL_ABS`, `PRICE_TOL_PCT`, `LATE_RECEIPT_GRACE_DAYS`, `QTY_TOLERANCE`).
  - The compose database uses demo credentials and publishes port 5432.
  - Database tests reseed per test and serialise through an advisory lock.
  - The container entrypoint always runs `/seed --if-empty` and then the given command (default `/server`), which is why `docker compose run --rm app /seed` reseeds.
  - `scripts/demo.sh` pauses for Enter only in a terminal.
  - The compose database port is bound to 127.0.0.1 and both services restart automatically, so the same file is safe to run on a public server.
