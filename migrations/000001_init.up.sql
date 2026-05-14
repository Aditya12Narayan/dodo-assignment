-- Dodo Payments — initial schema.
-- Money is always BIGINT minor units (cents). USD only. No floats.

CREATE EXTENSION IF NOT EXISTS pgcrypto;

-- ─────────────────────────────────────────────────────────────────────────────
-- businesses
-- ─────────────────────────────────────────────────────────────────────────────
CREATE TABLE businesses (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name       TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- ─────────────────────────────────────────────────────────────────────────────
-- api_keys
--   Format on the wire:   dk_<prefix>_<secret>
--   Storage:              prefix (lookup), secret_hash (sha256 of secret)
--   We never persist the plaintext secret.
-- ─────────────────────────────────────────────────────────────────────────────
CREATE TABLE api_keys (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    prefix      TEXT NOT NULL UNIQUE,
    secret_hash BYTEA NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at  TIMESTAMPTZ
);
CREATE INDEX idx_api_keys_business ON api_keys(business_id);

-- ─────────────────────────────────────────────────────────────────────────────
-- customers
-- ─────────────────────────────────────────────────────────────────────────────
CREATE TABLE customers (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    name        TEXT NOT NULL,
    email       TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX idx_customers_business ON customers(business_id, created_at DESC);

-- ─────────────────────────────────────────────────────────────────────────────
-- invoices
--   States:
--     draft         — created but not yet finalized (not used by API right now;
--                     reserved for future)
--     open          — finalized and payable
--     paid          — terminal: payment succeeded
--     void          — terminal: cancelled before payment
--     uncollectible — terminal: written off after repeated failures
-- ─────────────────────────────────────────────────────────────────────────────
CREATE TYPE invoice_state AS ENUM ('draft', 'open', 'paid', 'void', 'uncollectible');

CREATE TABLE invoices (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id        UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    customer_id        UUID NOT NULL REFERENCES customers(id),
    state              invoice_state NOT NULL DEFAULT 'open',
    total_amount_cents BIGINT NOT NULL CHECK (total_amount_cents >= 0),
    currency           TEXT   NOT NULL DEFAULT 'USD' CHECK (currency = 'USD'),
    due_date           DATE   NOT NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX idx_invoices_business_state ON invoices(business_id, state, created_at DESC);
CREATE INDEX idx_invoices_customer       ON invoices(customer_id);

-- ─────────────────────────────────────────────────────────────────────────────
-- invoice_line_items
--   Server computes invoice.total_amount_cents = SUM(quantity * unit_amount_cents).
--   Client-supplied totals are ignored.
-- ─────────────────────────────────────────────────────────────────────────────
CREATE TABLE invoice_line_items (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    invoice_id        UUID NOT NULL REFERENCES invoices(id) ON DELETE CASCADE,
    description       TEXT NOT NULL,
    quantity          INTEGER NOT NULL CHECK (quantity > 0),
    unit_amount_cents BIGINT  NOT NULL CHECK (unit_amount_cents >= 0),
    position          INTEGER NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX idx_line_items_invoice ON invoice_line_items(invoice_id, position);

-- ─────────────────────────────────────────────────────────────────────────────
-- payment_attempts
--   Records every call to the PSP — success, failure, or pending (e.g. PSP
--   timeout where we don't know the outcome).
-- ─────────────────────────────────────────────────────────────────────────────
CREATE TYPE payment_attempt_status AS ENUM ('pending', 'succeeded', 'failed');

CREATE TABLE payment_attempts (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    invoice_id      UUID NOT NULL REFERENCES invoices(id),
    business_id     UUID NOT NULL REFERENCES businesses(id),
    status          payment_attempt_status NOT NULL,
    card_token      TEXT NOT NULL,
    amount_cents    BIGINT NOT NULL,
    psp_ref         TEXT,
    failure_code    TEXT,
    failure_message TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at    TIMESTAMPTZ
);
CREATE INDEX idx_payment_attempts_invoice ON payment_attempts(invoice_id, created_at DESC);

-- ─────────────────────────────────────────────────────────────────────────────
-- idempotency_keys
--   (business_id, key) is unique. We cache the response body & status so that
--   a retry returns the exact same response without re-calling the PSP.
--   request_hash detects body-mismatch reuse (-> 422).
-- ─────────────────────────────────────────────────────────────────────────────
-- response_body is TEXT, not JSONB, so the replay returns BYTE-IDENTICAL output
-- to the original caller. JSONB would normalize whitespace and key order; an
-- idempotency contract should preserve the literal response bytes.
CREATE TABLE idempotency_keys (
    business_id     UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    key             TEXT NOT NULL,
    request_hash    BYTEA NOT NULL,
    response_status INTEGER NOT NULL,
    response_body   TEXT  NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (business_id, key)
);

-- ─────────────────────────────────────────────────────────────────────────────
-- webhook_endpoints
--   signing_secret is stored in plaintext. In production this column would be
--   encrypted at rest (KMS-wrapped) — documented as a known gap in DESIGN.md.
--   The secret is returned to the caller ONCE on create and never again.
-- ─────────────────────────────────────────────────────────────────────────────
CREATE TABLE webhook_endpoints (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id    UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    url            TEXT NOT NULL,
    signing_secret TEXT NOT NULL,
    active         BOOLEAN NOT NULL DEFAULT TRUE,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX idx_webhook_endpoints_business ON webhook_endpoints(business_id) WHERE active;

-- ─────────────────────────────────────────────────────────────────────────────
-- webhook_deliveries
--   This is the outbox. A row is inserted in the SAME transaction as the
--   invoice state change, then a background worker picks it up and POSTs to
--   the endpoint. Decouples API latency from receiver health.
-- ─────────────────────────────────────────────────────────────────────────────
CREATE TYPE webhook_delivery_status AS ENUM ('pending', 'succeeded', 'failed');

CREATE TABLE webhook_deliveries (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    endpoint_id        UUID NOT NULL REFERENCES webhook_endpoints(id) ON DELETE CASCADE,
    business_id        UUID NOT NULL REFERENCES businesses(id),
    event_id           UUID NOT NULL,
    event_type         TEXT NOT NULL,
    payload            JSONB NOT NULL,
    status             webhook_delivery_status NOT NULL DEFAULT 'pending',
    attempts           INTEGER NOT NULL DEFAULT 0,
    next_attempt_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_response_code INTEGER,
    last_error         TEXT,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    delivered_at       TIMESTAMPTZ
);
CREATE INDEX idx_webhook_deliveries_due
    ON webhook_deliveries(next_attempt_at)
    WHERE status = 'pending';
CREATE INDEX idx_webhook_deliveries_listing
    ON webhook_deliveries(business_id, status, created_at DESC);
