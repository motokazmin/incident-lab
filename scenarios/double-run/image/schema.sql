CREATE TABLE orders (
    id           BIGSERIAL PRIMARY KEY,
    seller_id    INT NOT NULL,
    amount_cents BIGINT NOT NULL,
    settled      BOOLEAN NOT NULL DEFAULT false,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    settled_at   TIMESTAMPTZ
);

CREATE INDEX idx_orders_unsettled ON orders (id) WHERE NOT settled;

CREATE TABLE settlement_runs (
    id            BIGSERIAL PRIMARY KEY,
    instance_id   TEXT NOT NULL,
    orders_count  INT NOT NULL,
    sellers_count INT NOT NULL,
    total_cents   BIGINT NOT NULL,
    started_at    TIMESTAMPTZ NOT NULL,
    finished_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE payouts (
    id           BIGSERIAL PRIMARY KEY,
    run_id       BIGINT NOT NULL REFERENCES settlement_runs(id),
    instance_id  TEXT NOT NULL,
    seller_id    INT NOT NULL,
    orders_count INT NOT NULL,
    amount_cents BIGINT NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_payouts_seller ON payouts (seller_id, id DESC);
