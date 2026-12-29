# Контекст сборки — папка сюжета.
FROM lab-base
RUN apk add --no-cache nats-server
# Внешние сервисы (продюсер заказов и склад) — готовые бинарники вне /srv/app.
COPY warehouse /tmp/warehouse
RUN mkdir -p /opt/warehouse \
 && cd /tmp/warehouse && go build -o /opt/warehouse/warehouse . \
 && rm -rf /tmp/warehouse
COPY orders /tmp/orders
RUN mkdir -p /opt/orders \
 && cd /tmp/orders && GOFLAGS=-mod=vendor go build -o /opt/orders/orders . \
 && rm -rf /tmp/orders
COPY service /srv/app
COPY image /tmp/image
RUN lab-setup
