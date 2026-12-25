CREATE TABLE accounts (
    id bigint PRIMARY KEY,
    customer_id int NOT NULL,
    balance_cents bigint NOT NULL DEFAULT 0,
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE payments (
    id bigserial PRIMARY KEY,
    account_id bigint NOT NULL REFERENCES accounts(id),
    customer_id int NOT NULL,
    amount_cents bigint NOT NULL,
    idempotency_key text NOT NULL DEFAULT '',
    charge_id text NOT NULL,
    status text NOT NULL DEFAULT 'captured',
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX payments_account_id_idx ON payments (account_id);

CREATE TABLE idempotency_keys (
    key text PRIMARY KEY,
    status text NOT NULL,
    response_json text,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- Счета 1..200 используются в фоновом трафике, 901..950 — выделены для проверок.
INSERT INTO accounts (id, customer_id, balance_cents)
SELECT i, i, CASE WHEN i <= 200 THEN 5000 ELSE 0 END
FROM generate_series(1, 1000) i;

-- Исторические пополнения прошлых дней (по одному на первые 200 счетов).
INSERT INTO payments (account_id, customer_id, amount_cents, idempotency_key, charge_id, status, created_at)
SELECT i, i, 5000, 'hist-' || i, 'ch_hist_' || i, 'captured', now() - (201 - i) * interval '1 hour'
FROM generate_series(1, 200) i;

INSERT INTO idempotency_keys (key, status, response_json, created_at)
SELECT
    p.idempotency_key,
    'completed',
    json_build_object(
        'payment_id', p.id,
        'account_id', p.account_id,
        'customer_id', p.customer_id,
        'amount_cents', p.amount_cents,
        'charge_id', p.charge_id,
        'status', p.status
    )::text,
    p.created_at
FROM payments p;
