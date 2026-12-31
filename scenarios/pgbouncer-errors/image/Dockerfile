# Контекст сборки — папка сюжета.
FROM lab-base
RUN apk add --no-cache pgbouncer \
 && (id pgbouncer >/dev/null 2>&1 || adduser -S -D -H pgbouncer) \
 && mkdir -p /etc/pgbouncer /run/pgbouncer /var/log/pgbouncer \
 && chown pgbouncer /run/pgbouncer /var/log/pgbouncer
COPY backend /tmp/backend
RUN mkdir -p /srv/app/bin /opt/fleet \
 && cd /tmp/backend \
 && GOFLAGS=-mod=vendor go build -o /srv/app/bin/shop ./cmd/shop \
 && GOFLAGS=-mod=vendor go build -o /opt/fleet/fleet ./cmd/fleet \
 && cp /opt/fleet/fleet /usr/local/bin/pool-probe \
 && rm -rf /tmp/backend
COPY image/userlist.txt /etc/pgbouncer/userlist.txt
RUN chmod 0644 /etc/pgbouncer/userlist.txt
COPY service /srv/app
COPY image /tmp/image
RUN lab-setup
# Роль приложения app: обычный логин (упирается в max_connections - superuser_reserved_connections).
RUN su postgres -c "pg_ctl -D /var/lib/postgresql/data -w start" >/dev/null \
    && psql -U postgres -d shop -v ON_ERROR_STOP=1 \
       -c "CREATE ROLE app LOGIN" \
       -c "GRANT CONNECT ON DATABASE shop TO app" \
       -c "GRANT USAGE ON SCHEMA public TO app" \
       -c "GRANT SELECT, INSERT, UPDATE ON products, orders TO app" \
       -c "GRANT USAGE, SELECT ON SEQUENCE orders_id_seq TO app" \
    && su postgres -c "pg_ctl -D /var/lib/postgresql/data -w -m fast stop" >/dev/null
