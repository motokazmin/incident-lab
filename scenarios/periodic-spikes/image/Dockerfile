# Контекст сборки — папка сюжета.
FROM lab-base
RUN apk add --no-cache redis
# Внутренний сервис прайсинга чужой команды: готовый бинарник вне /srv/app.
COPY pricing /tmp/pricing
RUN cd /tmp/pricing && go build -o /opt/pricing/pricing . && rm -rf /tmp/pricing
COPY service /srv/app
COPY image /tmp/image
RUN lab-setup
