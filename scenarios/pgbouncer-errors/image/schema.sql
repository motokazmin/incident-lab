CREATE TABLE products (
    id    INT PRIMARY KEY,
    name  TEXT NOT NULL,
    price INT NOT NULL,
    stock INT NOT NULL CHECK (stock >= 0)
);

CREATE TABLE orders (
    id          SERIAL PRIMARY KEY,
    customer_id INT NOT NULL,
    product_id  INT NOT NULL REFERENCES products(id),
    qty         INT NOT NULL CHECK (qty > 0),
    total       INT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX orders_customer_id_idx ON orders (customer_id, id DESC);

INSERT INTO products (id, name, price, stock)
SELECT g, 'Товар #' || g, 500 + (g * 37) % 2000, 100000
FROM generate_series(1, 100) g;

INSERT INTO orders (customer_id, product_id, qty, total, created_at)
SELECT ((g - 1) % 50) + 1,
       ((g - 1) % 100) + 1,
       1 + (g % 3),
       (500 + (((g - 1) % 100) + 1) * 37 % 2000) * (1 + (g % 3)),
       now() - (g || ' minutes')::interval
FROM generate_series(1, 200) g;
