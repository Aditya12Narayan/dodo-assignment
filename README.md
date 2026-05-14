# Dodo Invoice & Payment Service

A minimal invoice + payment service built for the Dodo Payments
backend take-home. Submission artifacts:

- **`DESIGN.md`** — primary deliverable. Data model, state machine,
  failure-mode walkthroughs, webhook design, API key model, what I cut,
  production-readiness gap.
- **`AI_USAGE.md`** — honest accounting of how AI was used and what
  decisions were mine.
- **`api/openapi.yaml`** — full API documentation.
- **`migrations/000001_init.up.sql`** — schema.
- **`test/integration/`** — the three required integration tests.

## Language: Go (not Rust)

The assignment prefers Rust but explicitly allows other languages with
justification. I used **Go** because I work in Go daily; spending the
4–6 hour budget on the Rust learning curve would have starved the
design work — which is the actual graded artifact. The state machine,
the row-lock-bounded payment flow, the outbox-based webhook delivery,
and the failure-mode reasoning are stack-agnostic and exactly what I
spent time on.

## Run it

Prerequisites: `docker` and `docker compose`. Nothing else.

```bash
docker compose up --build
```

This brings up:

- `postgres` (port 5432)
- `mock-psp` (port 9090) — the payment processor mock per spec
- `api` (port 8080) — the invoice service

On the first run with an empty database, the `api` container seeds a
demo business + one API key and prints the plaintext key to its logs
**exactly once**. Copy it before the logs scroll. Example:

```
=== DEMO API KEY (saved nowhere else) ===
dk_aBcD1234efgh_xyZ9000ABCDEFGHIJKL
=========================================
```

Tear down for a clean redo: `docker compose down -v`.

## curl examples

Set the key once:

```bash
export DODO_KEY="dk_…"   # paste from the api logs
```

### Create a customer

```bash
curl -s -X POST http://localhost:8080/v1/customers \
  -H "Authorization: Bearer $DODO_KEY" \
  -H "Content-Type: application/json" \
  -d '{"name":"Acme Co","email":"billing@acme.test"}'
```

### Create an invoice (server computes total)

```bash
CUSTOMER_ID="…"  # from previous response
curl -s -X POST http://localhost:8080/v1/invoices \
  -H "Authorization: Bearer $DODO_KEY" \
  -H "Content-Type: application/json" \
  -d "{
    \"customer_id\": \"$CUSTOMER_ID\",
    \"due_date\": \"2026-06-30\",
    \"line_items\": [
      {\"description\": \"Pro plan — May 2026\", \"quantity\": 1, \"unit_amount_cents\": 4900},
      {\"description\": \"Seat overages (3 users)\", \"quantity\": 3, \"unit_amount_cents\": 700}
    ]
  }"
```

### Pay successfully

```bash
INVOICE_ID="…"  # from previous response
curl -s -X POST http://localhost:8080/v1/invoices/$INVOICE_ID/pay \
  -H "Authorization: Bearer $DODO_KEY" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: $(uuidgen)" \
  -d '{"card_token":"tok_success"}'
```

### Pay with a declined card

```bash
curl -s -X POST http://localhost:8080/v1/invoices/$INVOICE_ID/pay \
  -H "Authorization: Bearer $DODO_KEY" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: $(uuidgen)" \
  -d '{"card_token":"tok_card_declined"}'
```

### Register a webhook endpoint and view deliveries

```bash
curl -s -X POST http://localhost:8080/v1/webhook_endpoints \
  -H "Authorization: Bearer $DODO_KEY" \
  -H "Content-Type: application/json" \
  -d '{"url":"https://webhook.site/<your-unique-uuid>"}'

# inspect deliveries
curl -s http://localhost:8080/v1/webhook_deliveries \
  -H "Authorization: Bearer $DODO_KEY"
```

The `signing_secret` is returned **once** on create — store it; it is
not retrievable again. Receivers verify the
`X-Dodo-Signature: t=…,v1=<hex>` header by computing
`HMAC-SHA256(secret, "{t}.{raw_body}")` and comparing.

## Tests

The three required integration tests live in `test/integration/`:

```bash
# in another terminal, with docker compose up running:
go test ./test/integration/...
```

They cover:

1. **Concurrent /pay** — 20 goroutines hammer the same invoice; we
   assert exactly one `succeeded` attempt and final state `paid`.
2. **Idempotency** — same `Idempotency-Key` + same body returns the
   cached response and the mock PSP's call counter shows exactly 1.
   Same key + different body returns `422 idempotency_key_mismatch`.
3. **PSP failure** — `tok_timeout` returns within ~5s (not 30s) with
   `202 Accepted` and a pending attempt; `tok_network_error` likewise.
   Invoice stays in `open` so a retry is possible.

## Demo Video

https://drive.google.com/file/d/10UliJst0E5AAsaf-3lWwAeYSS-uzWlBs/view?usp=sharing

The video covers, in order: (1) architecture overview, (2) live demo
of the curl flow above, (3) **unscripted** state-machine walkthrough,
(4) **unscripted** failure-mode walkthrough for one of the scenarios
in DESIGN.md §3.

## Layout

```
.
├── cmd/api/                # invoice service binary
├── cmd/mockpsp/            # mock PSP binary
├── internal/
│   ├── auth/               # API key gen, hashing, middleware
│   ├── config/             # env-based config
│   ├── customers/          # /v1/customers handlers
│   ├── db/                 # pgx pool + migration runner
│   ├── events/             # outbox writer
│   ├── invoices/           # state machine + handlers
│   ├── middleware/         # request_id, logger, recover
│   ├── money/              # int64 cents type (no floats)
│   ├── payments/           # POST /pay — row lock, idempotency, PSP call
│   ├── problem/            # error envelope
│   ├── psp/                # PSP HTTP client
│   └── webhooks/           # endpoint CRUD + delivery worker
├── migrations/             # SQL up/down + embed.FS
├── api/openapi.yaml        # API documentation
├── test/integration/       # the three required tests
├── docker-compose.yml
├── Dockerfile
├── DESIGN.md               # primary deliverable
└── AI_USAGE.md
```
