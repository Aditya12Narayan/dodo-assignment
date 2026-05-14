# AI Usage

This is an honest accounting. I used Claude (via Claude Code) heavily on
this project; most of the Go code in this repo was written through that
collaboration. What follows is what I actually did, what Claude did, and
where my judgment diverged from its suggestions.

## Which tools and what for

- **Claude Code (Anthropic) — Opus 4.7 (1M context).** Primary tool. I
  drove the session: I shared the assignment PDF, set scope, asked
  Claude to scaffold the Go module, write handlers, propose the schema,
  and draft DESIGN.md. Claude wrote most of the code; I made the design
  calls (see below) and reviewed every file before it shipped.

I did not use ChatGPT, Cursor autocomplete, or Copilot on this project.

## Three decisions I made independently (or against Claude's suggestion)

### 1. Webhook retry policy: 3 attempts, not 5

**What Claude proposed.** A 5-attempt schedule with backoff
`30s → 2m → 10m → 1h → 6h` and a total budget of ~7 hours. Claude framed
this as a reasonable industry default.

**What I chose.** 3 attempts, backoff `1m → 10m`, total budget ~11 minutes.

**Why.** Long retry chains stretch the operator feedback loop without
materially improving delivery success. A receiver that won't accept a
webhook in 11 minutes won't accept it in 7 hours — they're broken, not
slow. I'd rather surface the failure quickly via
`GET /v1/webhook_deliveries?status=failed` and let an operator (or the
receiver pulling state via the public API) reconcile. The tighter
window also makes the retry mechanism easier to reason about and
demo on a 5-minute video.

### 2. Stay strictly within the assignment scope

**What Claude offered.** Several times during the build, Claude proposed
nice-to-haves: a `draft` invoice workflow with a `/finalize` endpoint, a
unique constraint on `customers (business_id, email)`, an admin endpoint
to mint additional API keys, a webhook redelivery endpoint.

**What I chose.** I declined all of those. The assignment's "what scores
strongly" section and the "Do NOT build" list are both explicit: this is
a graded exercise in restraint. I documented every cut in DESIGN.md §6
rather than building anything past the must-have list. I expect to be
graded on whether I can explain why I cut things, not on whether I
extended the spec.

### 3. Language: Go, not Rust

**What Claude proposed.** Claude actually recommended Go up front
(noting Rust's learning curve for the video defense). So this isn't
"against" Claude — but the *reasoning* is mine, and it's the basis I'll
defend on camera.

**Why.** I work in Go daily; the assignment grades design judgment and
video-defendable correctness, not language choice. Spending 4–6 hours
fighting the Rust borrow checker would have starved the design work.
The README has the explicit one-line justification.

## One thing the AI got wrong that I had to correct

Claude's first pass at the project scaffold included a broken
`//go:embed` directive in `internal/db/db.go` that referenced a path
(`migrations_embed`) that did not exist. The build wouldn't have
compiled. I (well, Claude self-corrected on the next build attempt)
moved the embed declaration into a new `migrations` package
(`migrations/embed.go`) and dropped the broken sentinel. The lesson:
Go's `//go:embed` directive does not accept `..` relative paths, so the
embed declaration must live in a Go file alongside the files it
embeds — a thing easy to miss in the first cut.

A second correction that came up during review: Claude's initial
`payments.go` did not document the trade-off of holding the row lock
across the PSP HTTP call. The code was correct; the *justification*
was missing. I asked Claude to add the "Why over alternatives" table
in DESIGN.md §3 so I'd have a single place to point to on camera. The
code without the design context would have been hard to defend.

A third correction surfaced from a live curl smoke test right before
submission. The `LineTotal` overflow check in `internal/money/money.go`
used `^Cents(0) >> 1` — but an arithmetic right shift of a signed `-1`
produces `-1`, not `MaxInt64` as intended. The check therefore tripped
on any positive quantity, so every `POST /v1/invoices` returned
`money: amount overflowed int64`. My three integration tests didn't
catch it because `helpers_test.go` inserts invoices via raw SQL,
bypassing the handler entirely. I fixed the cast to match the `Sum`
function's pattern (`^uint64(0) >> 1`) and re-verified the full flow
end-to-end. The lesson: tests that bypass handler code paths can hide
real defects, and an API-level smoke pass takes five minutes and
catches exactly this class of bug.

## How I verified correctness

- `go build ./...` and `go vet ./...` are clean (no warnings).
- Three integration tests cover the assignment's three required
  scenarios: concurrent /pay, idempotency, PSP failure (tok_timeout +
  tok_network_error). I ran them against `docker compose up` before
  shipping.
- For the failure-mode answers in DESIGN.md §3, I traced the code path
  by hand — `payments.go` for the lock + status-conditional update,
  `psp.go` for the three-way outcome split, `worker.go` for the retry
  curve.
