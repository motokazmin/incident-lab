# Контекст сборки — папка сюжета.
FROM lab-base
RUN apk add --no-cache bind-tools tcpdump
COPY backend /tmp/backend
RUN mkdir -p /srv/app/bin /opt/dns /opt/pricing \
 && cd /tmp/backend \
 && CGO_ENABLED=0 go build -o /srv/app/bin/shop ./cmd/shop \
 && CGO_ENABLED=0 go build -o /opt/dns/dns ./cmd/dns \
 && CGO_ENABLED=0 go build -o /opt/pricing/pricing ./cmd/pricing \
 && CGO_ENABLED=0 go build -o /usr/local/bin/dns-probe ./cmd/dnsprobe \
 && rm -rf /tmp/backend
COPY service /srv/app
COPY image /tmp/image
RUN lab-setup
