# Контекст сборки — папка сюжета.
FROM lab-base
RUN apk add --no-cache nginx \
 && rm -rf /etc/nginx/http.d /var/log/nginx/* \
 && mkdir -p /run/nginx /var/log/nginx
COPY backend /tmp/backend
RUN mkdir -p /srv/app/bin \
 && cd /tmp/backend && go build -o /srv/app/bin/shop . \
 && rm -rf /tmp/backend
COPY image/nginx.conf /etc/nginx/nginx.conf
COPY service /srv/app
COPY image /tmp/image
RUN lab-setup
