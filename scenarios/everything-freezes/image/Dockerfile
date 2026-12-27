# Контекст сборки — папка сюжета.
FROM lab-base
RUN apk add --no-cache redis
# Предзагружаем ключи сессий в /var/lib/redis/dump.rdb прямо при сборке образа.
COPY seed /tmp/seed
RUN mkdir -p /var/lib/redis \
 && cd /tmp/seed && go build -o /tmp/seed-redis . \
 && redis-server --bind 127.0.0.1 --port 6379 --daemonize yes --dir /var/lib/redis --dbfilename dump.rdb --save "" --appendonly no \
 && i=0; until redis-cli ping 2>/dev/null | grep -q PONG; do i=$((i+1)); [ $i -gt 100 ] && exit 1; sleep 0.1; done \
 && /tmp/seed-redis \
 && redis-cli SHUTDOWN NOSAVE \
 && rm -rf /tmp/seed /tmp/seed-redis
COPY service /srv/app
COPY image /tmp/image
RUN lab-setup
