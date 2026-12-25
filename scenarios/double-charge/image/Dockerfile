# Контекст сборки — папка сюжета.
FROM lab-base
# Платёжный шлюз — чужая система: готовый бинарник вне /srv/app.
COPY psp /tmp/psp
RUN cd /tmp/psp && go build -o /opt/psp/psp . && rm -rf /tmp/psp
COPY service /srv/app
COPY image /tmp/image
RUN lab-setup
