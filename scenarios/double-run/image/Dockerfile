# Контекст сборки — папка сюжета.
FROM lab-base
# Банковский шлюз выплат — чужая система: готовый бинарник вне /srv/app.
COPY bank /tmp/bank
RUN cd /tmp/bank && go build -o /opt/bank/bank . && rm -rf /tmp/bank
COPY service /srv/app
COPY image /tmp/image
RUN cp /tmp/image/lab-replica /usr/local/bin/lab-replica \
    && chmod 0755 /usr/local/bin/lab-replica \
    && lab-setup \
    && echo "host all all 10.20.0.0/16 trust" >> /var/lib/postgresql/data/pg_hba.conf
