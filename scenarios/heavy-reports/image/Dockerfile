# Контекст сборки — папка сюжета.
FROM lab-base
# Внутреннее ядро ERP чужой команды: готовый бинарник вне /srv/app.
COPY erp /tmp/erp
RUN cd /tmp/erp && go build -o /opt/erp/erp . && rm -rf /tmp/erp
COPY service /srv/app
COPY image /tmp/image
RUN lab-setup
