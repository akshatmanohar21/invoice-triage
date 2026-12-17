# AGENTS.md — Invoice Triage ("Why is this invoice blocked?")

You are building a small, runnable demo: an accounts-payable exception triage app. Read this file first, then the docs in `docs/` in the order listed below. Do not start coding until you have read all of them.

## Reading order

1. `docs/SPEC.md` — the product, schema, rules, actions, webhook, screens, seed data. **Source of truth.**
2. `docs/ARCHITECTURE.md` — Go stack, repo layout, package responsibilities, conventions.
3. `docs/BUILD_PLAN.md` — the phases to build in, with a checklist. Work in this order.
4. `docs/ACCEPTANCE.md` — what "done" means. Verify every item by running the app.
5. `docs/DEMO_SCRIPT.md` — the 90-second demo that `scripts/demo.sh` must follow.
6. `docs/decisions.md` — running log of why things are the way they are.

## Decisions log (you keep it up to date)

- This is a solo project. `docs/decisions.md` is the owner's decision log, kept short and informal.
- Add a short numbered entry whenever you add a dependency, change the schema, a rule or a tolerance, deviate from the docs, or choose something where `SPEC.md` was silent.
- Don't rewrite old entries. If a decision changes, add a new entry and mark the old one `(replaced by #N)`.
- Anything on the out-of-scope list needs the owner's say-so first.
- Mention new entries in your end-of-phase report.

## What this is

Three-way matching compares a purchase order, a goods receipt (GRN) and a supplier invoice. The product is **not** the matching; it is the **triage**: one screen per blocked invoice with one plain-language reason, the evidence, exactly one action, and an append-only audit trail.

## Stack (fixed)

- Go 1.23+, `github.com/go-chi/chi/v5`, standard `html/template`, `net/http`.
- PostgreSQL 16 via `github.com/jackc/pgx/v5` with plain SQL strings. No ORM, no query builder, no migration framework.
- Money: `numeric(14,2)` in Postgres, `github.com/shopspring/decimal` in Go. **Never `float64` for money or quantities.**
- Plain HTML + one CSS file. No JavaScript at all, no npm, no CSS framework.
- `docker compose up` must serve http://localhost:8000 with schema applied and seed loaded, no manual step.

## Hard rules

- Use the exact SQL, strings, numbers and rules in `docs/SPEC.md` verbatim. Do not invent features, screens, reason codes or columns.
- Exactly one reason per invoice; the four checks run in a fixed order with an early return each.
- `internal/matching` is pure: no database calls, no I/O, no time.Now.
- No AI/LLM anywhere in the app. `grep -ri "openai\|anthropic\|llm\|gpt" cmd internal web` must return nothing.
- Audit rows are never updated or deleted (a DB trigger enforces this; keep it).
- Seed exactly six invoices. No seventh scenario.
- If a requirement is unclear, choose the smaller thing and record the choice in `README.md` under "Decisions".
- Keep the code small enough to read in one sitting (about twenty minutes). Prefer plain functions and structs over abstractions, SQL strings over builders, templates over components.
- Do not put personal names, usernames or local filesystem paths in any file, comment, seed value or README.

## Working agreement

- Build phase by phase per `docs/BUILD_PLAN.md`; tick the checklist as you go and run the relevant tests before moving on.
- After each phase: `go build ./...`, `go vet ./...`, `go test ./...`.
- Run the app and check behaviour yourself; do not claim something works without running it.
- Report failures plainly with the output. Do not skip or weaken tests to get green.
- Do not commit unless asked.
