# Контекст сборки — папка сюжета.
FROM lab-base
# Экспортёр аналитики — чужая система: готовый бинарник вне /srv/app.
COPY bi /tmp/bi
RUN mkdir -p /opt/bi && cd /tmp/bi && go build -o /opt/bi/exporter . && cp /opt/bi/exporter /usr/local/bin/bi-probe && rm -rf /tmp/bi
COPY service /srv/app
COPY image /tmp/image
RUN lab-setup
# Роль аналитики bi_reader: только чтение stock и orders.
RUN su postgres -c "pg_ctl -D /var/lib/postgresql/data -w start" >/dev/null \
    && psql -U postgres -d shop -v ON_ERROR_STOP=1 \
       -c "CREATE ROLE bi_reader LOGIN" \
       -c "GRANT CONNECT ON DATABASE shop TO bi_reader" \
       -c "GRANT USAGE ON SCHEMA public TO bi_reader" \
       -c "GRANT SELECT ON stock, orders TO bi_reader" \
    && su postgres -c "pg_ctl -D /var/lib/postgresql/data -w -m fast stop" >/dev/null
