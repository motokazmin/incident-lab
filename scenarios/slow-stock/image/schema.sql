CREATE TABLE stock (
    id         INT PRIMARY KEY,
    category   TEXT NOT NULL,
    sku        TEXT NOT NULL,
    name       TEXT NOT NULL,
    price      INT NOT NULL,
    qty        INT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    details    TEXT NOT NULL
);

CREATE TABLE orders (
    id         BIGSERIAL PRIMARY KEY,
    stock_id   INT NOT NULL REFERENCES stock(id),
    qty        INT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 2 000 живых товаров, строка ~1,5 КБ inline (ниже TOAST_TUPLE_THRESHOLD = 2032 Б),
-- вся таблица ~3,2 МБ (~400 страниц).
INSERT INTO stock (id, category, sku, name, price, qty, details)
SELECT
    i,
    'cat-' || (i % 10),
    'SKU-' || lpad(i::text, 5, '0'),
    'Item #' || i,
    500 + (i % 100) * 10,
    100 + (i % 50),
    repeat('spec=standard;warehouse=msk-1;', 48) || 'id=' || i
FROM generate_series(1, 2000) AS i;

VACUUM ANALYZE stock;
