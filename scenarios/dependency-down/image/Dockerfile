# Контекст сборки — папка сюжета.
FROM lab-base
# Внешний сервис расчёта бонусных баллов чужой команды: готовый бинарник вне /srv/app.
COPY loyalty /tmp/loyalty
RUN cd /tmp/loyalty && go build -o /opt/loyalty/loyalty . && rm -rf /tmp/loyalty
COPY service /srv/app
COPY image /tmp/image
RUN lab-setup
