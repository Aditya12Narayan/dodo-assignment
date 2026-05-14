# Design — Dodo Invoice & Payment Service

This document covers the seven sections requested in the assignment.
Where I deliberately stopped short of building something, I say so.

---

## 1. Data Model

Nine tables. Money is `BIGINT` cents with `CHECK (>= 0)`. Currency is a
`CHECK (currency = 'USD')` column constraint — single-currency is a schema
invariant, not a hopeful comment.

```
businesses
   │1
   │
   │N
   ├── api_keys                    prefix (UNIQUE), sha256(secret) hash
   ├── customers
   ├── invoices ─────────┬────── invoice_line_items   (server computes total)
   │                     └────── payment_attempts     (pending/succeeded/failed)
   ├── idempotency_keys           PK (business_id, key)
   ├── webhook_endpoints          signing_secret (plaintext — see §5)
   └── webhook_deliveries         outbox + tracker in one table
```

### Per-table choices

| Table | PK | Critical indexes | Notes |
|---|---|---|---|
| `businesses` | UUID v4 (`gen_random_uuid`) | — | tiny, low-cardinality root |
| `api_keys` | UUID | `prefix UNIQUE`, `(business_id)` | hash on disk; constant-time compare on read |
| `customers` | UUID | `(business_id, created_at DESC)` | no email-unique constraint (spec doesn't require it) |
| `invoices` | UUID | `(business_id, state, created_at DESC)` | composite supports the `?state=` listing |
| `invoice_line_items` | UUID | `(invoice_id, position)` | `position` preserves client-supplied order |
| `payment_attempts` | UUID | `(invoice_id, created_at DESC)` | append-only history |
| `idempotency_keys` | (business_id, key) | composite PK = the lookup | `request_hash` detects body-mismatch reuse |
| `webhook_endpoints` | UUID | `(business_id) WHERE active` | partial index — only active ones get scanned |
| `webhook_deliveries` | UUID | `(next_attempt_at) WHERE status='pending'`, `(business_id, status, created_at DESC)` | partial index keeps worker scans cheap |

### Primary key strategy

UUID v4 via Postgres `gen_random_uuid()`. The tradeoff is index locality —
random UUIDs are not insert-friendly, and at high write volume they fragment
B-tree leaf pages. For this assignment volume that's a non-issue. **At 100x
scale** I would move PKs to UUID v7 (time-ordered) to restore locality
without giving up the public-id property of "looks like a UUID." Bigserial
would also work but leaks volume to API consumers (you can guess invoice
counts), which is the reason I avoided it.

### What I'd change at 100x scale

- **Partition `invoices` and `payment_attempts` by `created_at`** monthly,
  drop old partitions instead of `DELETE`.
- **Partition `webhook_deliveries`** similarly; the partial index is the
  bottleneck once the table is tens of millions of rows. Worker scans
  `(next_attempt_at)` and that index keeps growing.
- **Outbox → CDC**: at scale, replace the polling worker with logical
  replication to Kafka. Today's polling at 2s is fine for ~hundreds of
  events/sec; not for tens of thousands.
- **API key index**: the `prefix` is already unique and tiny. No change.
- **PKs**: UUID v7 (as above).

---

## 2. Invoice State Machine

```
   ┌────────┐    finalize       ┌──────┐
   │ draft  │ ────────────────▶ │ open │
   └────────┘                   └──┬───┘
                                   │
           ┌───────────────────────┼───────────────────────┐
           │ payment_succeeded     │ explicit_void         │ exhausted_retries
           ▼                       ▼                       ▼
       ┌─────────┐             ┌────────┐         ┌────────────────┐
       │  paid   │             │  void  │         │ uncollectible  │
       └─────────┘             └────────┘         └────────────────┘
       (terminal)              (terminal)              (terminal)
```

**States.** `draft` and `open` are non-terminal; `paid`, `void`,
`uncollectible` are terminal. Terminal means the row never transitions
again — refunds (which we don't build) would be a separate
`refund_attempts` table that does not change `invoices.state`.

**Reachable in v1 API.** Only `open → paid` is wired in via
`POST /invoices/{id}/pay`. New invoices are created in `open` directly
(no `draft` step) because the spec implies invoices are immediately
payable. `void` and `uncollectible` are admin-only transitions — I kept
them in the schema enum because they're part of the long-term shape, but
I did not build endpoints to reach them. That's a deliberate cut.

**Reversibility.** None of the terminal transitions are reversible.
A "paid" invoice that needs to be unwound becomes a refund record on a
separate row; `invoices.state` does not move backwards.

**Invalid transitions are rejected at two layers:**
1. **Application** (`internal/invoices/state.go`): a `Transition(from, to)`
   guard returns an error before any SQL runs.
2. **Storage**: the `/pay` flow uses a status-conditional `UPDATE invoices
   SET state='paid' WHERE id=$1 AND state='open'` so that even if the
   application layer is wrong, the database itself refuses the transition.
   With the row-lock in place this is belt-and-braces, but it documents
   the invariant in SQL where it belongs.

Invalid transitions surface to the caller as `409 Conflict` with
`code: invoice_terminal` or `invoice_not_payable`.

---

## 3. Payment Correctness & Failure Modes

**Concurrency mechanism: PostgreSQL row-level `SELECT FOR UPDATE`.**

`POST /pay` opens a transaction, takes a row lock on the invoice with
`SELECT … FOR UPDATE`, and holds that lock across the PSP HTTP call. The
lock duration is bounded by `PSP_TIMEOUT_MS` (default 5s). At commit, the
state change and the outbox insert and the idempotency cache row all land
atomically. Why over alternatives:

| Alternative | Why not |
|---|---|
| Advisory lock | Same correctness; less ergonomic to debug; row lock surfaces in `pg_locks` predictably |
| Optimistic concurrency (version column) | Loses races more aggressively under contention. The losing client wasted a PSP call. |
| Serializable isolation | Heavy hammer; serialization errors are retryable but bubble up as 40001 which I'd then have to translate. Wasted complexity. |
| Status-conditional UPDATE alone | Two callers both reach the PSP, both succeed, only one wins the UPDATE — **double-charge**. Unsafe. |

Trade-off I accept: holding a DB row lock across a remote HTTP call is
generally not free. Bounded by `PSP_TIMEOUT_MS` it's safe here. At higher
scale I would split into a two-phase state machine with a `processing`
intermediate state and release the lock between phases.

### (a) Two concurrent `POST /pay` for the same invoice, different idempotency keys

One transaction acquires the row lock and proceeds; the other blocks on
`FOR UPDATE` until the first commits. When the second wakes up, the
invoice state is `paid`, the terminal-state guard fires, the second
caller gets `409 invoice_terminal` and the second PSP call is never made.

**Test:** `test/integration/concurrent_pay_test.go` fires 20 concurrent
calls and asserts exactly one `payment_attempts` row with status
`succeeded`.

### (b) PSP times out (tok_timeout, 30s)

The PSP client's `http.Client.Timeout` is 5s. At 5s the context fires,
the request is cancelled, `Charge` returns `OutcomeUncertain` with the
deadline error. We **do not** transition the invoice. The
`payment_attempts` row stays `pending` with the timeout in
`failure_message`. The API returns **202 Accepted** with the attempt id.

The caller now knows: the charge may or may not have happened. The only
correct recovery is reconciliation — either a follow-up call to the
PSP's "get charge by idempotency key" API (real PSPs have this; the mock
does not) or a manual operator check. We pass our internal `attempt_id`
to the PSP as `idempotency_hint` so a real PSP would dedupe on its side.

I deliberately do NOT emit a `invoice.payment_failed` webhook here — that
would be a lie. The attempt is `pending`, not failed.

**Test:** `test/integration/psp_failure_test.go::TestPSPTimeout_DoesNotHang_LeavesRecoverableState`.

### (c) PSP returns success, but our service crashes before persisting

This is the genuinely hard one. Honest answer: **in the current
implementation, the customer could be double-charged on retry.** Here's
why and what mitigates it:

If we crash before commit, the transaction rolls back — the
`payment_attempts` row vanishes and so does the idempotency cache row.
On retry with the same `Idempotency-Key`, the idempotency table has no
record, so we call the PSP again. The PSP charges again.

**Mitigations in place:**
- We send our `attempt_id` to the PSP as `idempotency_hint`. A real PSP
  (Stripe, Adyen, etc.) honors this and refuses to double-charge. The
  mock PSP in this repo does *not* honor it — that's a known limitation
  of the test harness, not the service design.
- The pending `payment_attempts` row is written **before** the PSP call
  and inside the same transaction, so as long as we get to commit, the
  attempt is recoverable.

**Mitigations I did not build, with reasons:**
- 2PC / saga choreography would close the gap durably. Out of scope for
  4–6 hours and adds operational complexity I'd rather defend on its own
  merits.
- An external "in-flight charges" log written before the PSP call (so we
  know what we sent even if we crash) would also close the gap. This is
  the standard production pattern; I'd build it next.

### (d) Idempotency key reused with a different request body

Reject with `422 idempotency_key_mismatch`. The cached
`idempotency_keys.request_hash` is `sha256` of the raw request body. On
replay we recompute and compare; a mismatch is a client bug (probably
recycling a UUID across unrelated requests), and silently returning the
cached response would be the wrong behavior.

**Test:**
`test/integration/idempotency_test.go::TestIdempotency_SameKey_DifferentBody_Returns422`.

### (e) `POST /pay` on a `paid` invoice

The transaction acquires the lock, reads `state='paid'`, the terminal
guard fires, we return `409 invoice_terminal` **without** calling the
PSP. No double-charge is possible because we never reach the PSP.

This is also what protects against the racing-second-caller from (a)
once the first has committed.

---

## 4. Webhook Design

### Signing

`HMAC-SHA256` over `"{unix_timestamp}.{raw_body}"` using the
endpoint's per-row signing secret. Sent as a single header:

```
X-Dodo-Signature: t=1731412345,v1=<hex>
```

This is the same shape Stripe uses; receivers verify by computing the
HMAC themselves and comparing. **Replay protection:** receivers should
reject signatures where `now - t > 5 minutes` (documented in OpenAPI).
We don't store delivered nonces — the timestamp window is the
replay barrier, traded against perfect replay defense for simplicity.

### Retry policy

Concrete numbers, no hand-waving:

- **Max attempts: 3** (the first attempt + 2 retries)
- **Backoff:** 0s → 1m → 10m
- **Total budget:** ~11 minutes from event creation to giving up
- **After 3 failures:** `status='failed'`, surfaced via
  `GET /v1/webhook_deliveries?status=failed`

I deliberately chose tight numbers. The rationale: receivers that are
healthy will succeed in the first attempt; receivers that are broken
will not heal in an hour. Long backoff chains just stretch the operator's
"why is my system broken" feedback loop. If a receiver needs help, the
list endpoint is how an operator finds out fast.

### Reconciliation for exhausted deliveries

`GET /v1/webhook_deliveries?status=failed` returns the dead-letter list
with the last response code and last error string. The expected operator
flow is: fix the receiver, then either (a) replay specific deliveries
via a future `POST /v1/webhook_deliveries/{id}/redeliver` endpoint
(not built — see §6), or (b) the receiver pulls invoice state via the
public API and reconciles itself. The latter is what most production
systems actually do, because webhook losses are inevitable.

### Why delivery is decoupled from the API path

Webhook delivery is a polling worker that reads the `webhook_deliveries`
outbox table. The outbox row is inserted in the **same transaction** as
the state change that produced the event — either both land or neither
does, which is the standard outbox guarantee.

The worker runs as a goroutine inside the API binary today. At scale this
becomes a separate process; with `FOR UPDATE SKIP LOCKED` on the claim
query, you can run N workers across N pods without coordination.

The decoupling matters because:
- A slow receiver must not slow down `/pay` responses.
- A flaky receiver must not block invoice state changes.
- Retry policy is a worker concern, not a request-handler concern.

---

## 5. API Key Model

**Generation.** Two random byte strings (8 bytes for the prefix, 16 for
the secret), base32-encoded, lowercased. Concatenated with a version
prefix: `dk_<prefix>_<secret>`.

**Storage.** The `api_keys` table stores `prefix` (indexed, unique) and
`secret_hash = sha256(secret)`. We **never** persist the plaintext
secret — once returned in the create response, it's gone server-side.

**Transmission.** `Authorization: Bearer dk_…` over TLS. The token is in
the header, never in a query string (where it'd leak into access logs).

**Verification.** Auth middleware splits on `_`, looks up by prefix
(unique index, single row), hashes the supplied secret, and constant-
time compares against the stored hash. The "no row" and "wrong hash"
errors are returned identically (`401 unauthorized`) so an attacker
can't probe which prefixes exist.

**Rotation.** Create a new key, dual-use both for an overlap window,
revoke the old one. (We expose creation in a future admin flow — out of
scope here; the demo seeder mints the first key.)

**Revocation.** `revoked_at` timestamp column. The auth middleware
rejects keys where `revoked_at IS NOT NULL`. No deletion — we want the
key history for audit.

**Blast radius if leaked.** A leaked key gives full access to that
business's resources. **Not** cross-tenant: every query is scoped by
`business_id` derived from the authenticated key. There is no global
"admin" key in the schema.

Mitigation if a leak is suspected: revoke immediately (operator action),
mint a new one, audit `payment_attempts` and `webhook_deliveries`
created within the suspect window for fraud.

---

## 6. What I Cut and Why

Five deliberate cuts:

1. **Refunds and partial payments.** Out of scope per the brief. I'd add a
   `refunds` table that links to `payment_attempts`, with its own state
   machine. Important: refunds do not change `invoices.state` — `paid`
   stays terminal.

2. **A "draft → finalize" workflow.** I kept `draft` in the enum because
   it's part of the long-term shape, but no v1 endpoint creates draft
   invoices. Adding it would require `POST /invoices/{id}/finalize` and
   editability on draft line items. The spec implies invoices are
   immediately payable, so I default to `open` on create.

3. **Explicit `void` and `uncollectible` transitions.** Same reasoning —
   they're in the enum, not in the API. Both are admin-flavored actions
   that I'd build behind a separate admin API surface, not the public one.

4. **Webhook redelivery endpoint.** `GET /v1/webhook_deliveries?status=failed`
   surfaces the dead-letter list, but I did not build
   `POST /v1/webhook_deliveries/{id}/redeliver`. Operator reconciliation is
   manual today; the operator can either fix the receiver and wait for
   the next event, or rely on the receiver pulling state from the public
   API. The redelivery endpoint is small but it's tooling, not correctness.

5. **Production rate limiting.** Discussed in §7. Building it badly is
   worse than not building it.

---

## 7. Production Readiness Gap

If this shipped tomorrow, the top three things missing:

1. **Observability.** Structured logs are there, but there are no metrics
   (`prometheus`/`OTel`), no tracing across the API → DB → PSP → webhook
   chain, no dashboard. The single most important add: an alert when the
   `webhook_deliveries` table has a non-trivial backlog of `status='pending'
   AND next_attempt_at < NOW() - 5m` — that's the "worker is stuck"
   signal.

2. **Audit log.** Every invoice state change should append to an
   `invoice_state_changes` table with `(invoice_id, from_state, to_state,
   actor, request_id, occurred_at)`. Today we have `payment_attempts` as a
   de-facto audit for one transition; that's not enough.

3. **Rate limiting.** Per-business token bucket on the auth middleware,
   stored in Redis or Postgres advisory locks. Important not just for
   abuse but for self-protection — a customer with a misbehaving
   integration shouldn't be able to drown out the worker.

Honourable mentions: webhook redelivery API (§6 cut #4), encrypted-at-
rest column for `webhook_endpoints.signing_secret`, and a real
reconciliation API surface for `payment_attempts.status='pending'`
(uncertain outcomes — §3(b) & (c)).
