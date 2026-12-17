# ARCHITECTURE

Go implementation of `docs/SPEC.md`. Small on purpose: it should be readable in one sitting, about twenty minutes.

## Stack

| Concern | Choice |
|---|---|
| Language | Go 1.23+ |
| Router | `github.com/go-chi/chi/v5` |
| Templates | standard `html/template`, files embedded with `go:embed` |
| Database | PostgreSQL 16 |
| Driver | `github.com/jackc/pgx/v5` (use `pgxpool`), plain SQL strings |
| Decimals | `github.com/shopspring/decimal` |
| Tests | standard `testing` package |
| Packaging | multi-stage Dockerfile, static binaries, `docker compose` |

No ORM, no query builder, no migration tool, no JavaScript, no CSS framework.

## Repository layout

Create exactly this structure in the project root:

```
invoice-triage/
  AGENTS.md
  README.md
  go.mod
  go.sum
  Dockerfile
  docker-compose.yml
  docker-entrypoint.sh
  db/schema.sql
  cmd/
    server/main.go          # wiring: config, pool, wait-for-db, schema-if-missing, router, listen
    seed/main.go            # `go run ./cmd/seed [--if-empty]`
  internal/
    config/config.go        # env-overridable constants (tolerances, DB URL, port, actor)
    db/db.go                # pool, WaitForDB, ApplySchemaIfMissing, small query helpers
    matching/matching.go    # PURE rules + snapshot/result types + headline templates
    matching/matching_test.go
    persist/persist.go      # load snapshot from DB, save match result (exception + status + audit)
    actions/actions.go      # the four actions, one tx + one audit event each
    audit/audit.go          # Write(tx, event) and read queries; no update/delete
    webhook/webhook.go      # POST /webhooks/erp: validate, idempotency, insert, match
    webhook/hash.go         # canonical JSON + sha256 (shared with seed)
    webhook/idempotency_test.go
    seed/seed.go            # data + expected reasons + PASS/FAIL table
    format/format.go        # Indian digit grouping, ₹ amounts, dates ("12 Dec 2026")
    format/format_test.go
    web/handlers.go         # queue, detail, invoices, audit, healthz, action POST
    web/render.go           # template loading (embed), helper funcs
  web/
    templates/base.html
    templates/queue.html
    templates/detail.html
    templates/audit.html
    templates/invoices.html
    static/app.css
    embed.go                # //go:embed templates static
  scripts/
    demo.sh
    events/invoice-1002.json
  docs/ ...
```

## Package responsibilities and boundaries

- `matching` imports nothing from the rest of the repo except `decimal`. No `database/sql`, no `pgx`, no `time.Now()`, no logging. Input: a `Snapshot` (invoice header, invoice lines, PO lines, receipts with lines and status, supplier terms). Output: a `Result` (`Matched bool`, `Reason`, `NextAction`, `Headline`, `Evidence`). It also owns the headline templates, which take already-formatted strings from `format`.
- `persist` is the only place that turns a DB state into a `Snapshot` and a `Result` into rows. Both webhook ingest and actions call it, inside their own transaction (pass a `pgx.Tx` or an interface satisfied by both pool and tx).
- `actions` implements the four actions. Each function: begin tx → lock/load the open exception (`SELECT … FOR UPDATE`) → check `expected_reason_code` (422) and status (409) → do the change → one `action.*` audit row → re-match where the spec says → commit.
- `audit` exposes `Write` and read queries only. Never write `UPDATE`/`DELETE` against `audit_event`.
- `webhook` owns validation, hashing, idempotency ordering and the insert path. `hash.go` exposes one `PayloadHash(body []byte) string` used by both the handler and the seed.
- `web` handlers are thin: load → render. They do not contain rules. Money and dates are formatted by template funcs that call `format`.
- `config` holds `PriceTolAbs`, `PriceTolPct`, `LateReceiptGraceDays`, `QtyTolerance`, the actor `analyst@demo`, `DATABASE_URL`, `PORT`, each env-overridable with the defaults from the spec.

## Conventions

- **Money and quantities are `decimal.Decimal`.** Scan `numeric` columns into a type that converts losslessly (e.g. scan to `string` then `decimal.NewFromString`, or implement `sql.Scanner`/pgx codec). Send decimals as strings with explicit `::numeric`. Never `float64`.
- **Dates:** `date` columns map to `time.Time` at UTC midnight; compare by calendar day. Day gaps are computed on dates only.
- **Errors:** return errors up; handlers translate: validation → 422 JSON `{"error": "...", "field": "..."}`, wrong reason code → 422 naming the allowed action, resolved exception → 409, unexpected → 500.
- **Transactions:** one per webhook event, one per action. No partially applied state.
- **Evidence** is stored as `jsonb` in `exception.evidence` and also rendered from the live tables on the detail page; the stored copy is the audit record of what was true at block time.
- **No globals** beyond config; pass the pool/handlers explicitly.
- **HTML:** `html/template` auto-escaping on; no `template.HTML` casts on user data.
- **Comments:** only where the reason is non-obvious (e.g. rule precedence, "later of two GRNs").

## Startup and container flow

`docker-compose.yml`: services `db` (postgres:16, volume, `db/schema.sql` mounted into `/docker-entrypoint-initdb.d/`, healthcheck with `pg_isready`) and `app` (depends on `db` healthy, port `8000:8000`).

`docker-entrypoint.sh` in the app image:

1. wait for Postgres (the server binary also retries on startup);
2. `/seed --if-empty` — applies `db/schema.sql` only if the `supplier` table is missing, then seeds once;
3. `exec /server`.

A second `docker compose up` must not fail on existing tables and must not wipe data. To reset: `docker compose run --rm app /seed` (no flag truncates and reseeds), documented in the README.

Dockerfile: multi-stage; build stage `golang:1.23`, `CGO_ENABLED=0`, builds `/server` and `/seed`; final stage minimal (e.g. `alpine` with `sh` for the entrypoint) containing both binaries, `db/schema.sql`, and the entrypoint script.

## Routes

| Method | Path | Purpose |
|---|---|---|
| GET | `/` | exception queue (+ `?reason=` filter) |
| GET | `/exceptions/{invoice_id}` | detail screen |
| POST | `/exceptions/{invoice_id}/action` | run the one action; form field `expected_reason_code` |
| GET | `/invoices` | all invoices |
| GET | `/audit` | global audit trail |
| POST | `/webhooks/erp` | document ingest |
| GET | `/healthz` | `{"ok": true}` after `SELECT 1` |
| GET | `/static/*` | CSS |

The action POST is a plain HTML form (no JavaScript); on success redirect (303) back to the detail page.

## Testing strategy

- `internal/matching`: table-driven tests on in-memory snapshots, no DB (see `docs/BUILD_PLAN.md` Phase 7 for the required cases).
- `internal/format`: Indian grouping (`587640` → `5,87,640`, `1200` → `1,200`, whole amounts without paise).
- `internal/webhook` idempotency and action tests run against the seeded Postgres from compose. Read the connection string from `TEST_DATABASE_URL`; skip with a clear message if unset. Reseed in `TestMain` so tests are repeatable.
