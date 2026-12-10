#!/usr/bin/env bash
# Первоначальная установка incident-lab для нового пользователя:
# проверяет окружение, скачивает Firecracker и ядро, собирает образы сюжетов и веб-интерфейс.
# Использование: install.sh [--rebuild]
set -euo pipefail
cd "$(dirname "$0")/.."

rebuild=
case "${1:-}" in
  "") ;;
  --rebuild) rebuild=1 ;;
  *) echo "использование: $0 [--rebuild]" >&2; exit 2 ;;
esac

echo "==> 1/4 Проверка окружения"
scripts/check-env.sh

echo "==> 2/4 Firecracker и гостевое ядро"
if [ -n "$rebuild" ] || [ ! -x .data/fc/firecracker ] || [ ! -f .data/fc/vmlinux ]; then
  scripts/setup-firecracker.sh
else
  echo "Firecracker и ядро уже установлены в .data/fc (пропуск)"
fi

echo "==> 3/4 Образы и диски сюжетов"
missing=
for dir in scenarios/*/; do
  [ -f ".data/images/$(basename "$dir").ext4" ] || missing=1
done
if [ -n "$rebuild$missing" ]; then
  scripts/build-images.sh
else
  echo "Все диски сюжетов уже собраны в .data/images (пропуск)"
fi

echo "==> 4/4 Веб-интерфейс и сервер"
if [ -n "$rebuild" ] || [ ! -f web/dist/index.html ]; then
  (cd web && npm ci && npm run build)
else
  echo "Веб-интерфейс уже собран в web/dist (пропуск)"
fi

go build -o /dev/null ./platform/cmd/server

cat <<'EOF'

Установка завершена!
Чтобы запустить полигон, выполните:
  scripts/run.sh

После запуска откройте в браузере:
  http://127.0.0.1:8090
EOF
