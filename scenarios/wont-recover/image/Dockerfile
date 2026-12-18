# Контекст сборки — папка сюжета.
FROM lab-base
# Внешний сервис расчёта доставки чужой команды: готовый бинарник вне /srv/app.
COPY delivery /tmp/delivery
RUN cd /tmp/delivery && go build -o /opt/delivery/delivery . && rm -rf /tmp/delivery
COPY service /srv/app
COPY image /tmp/image
RUN lab-setup
