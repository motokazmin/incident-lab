#!/usr/bin/env bash
# Собирает агент, базовый образ и диски сюжетов в .data/images.
# Использование: build-images.sh [id ...], без аргументов — все сюжеты.
# Диск пересобирается, только если образ изменился.
set -euo pipefail
cd "$(dirname "$0")/.."

for cmd in go docker; do
  command -v "$cmd" >/dev/null 2>&1 || { echo "не найдена утилита '$cmd'" >&2; exit 1; }
done
docker info >/dev/null 2>&1 || {
  echo "Docker daemon недоступен или нет прав: запустите docker и проверьте членство в группе docker" >&2
  exit 1
}

ctx=$(mktemp -d); trap 'rm -rf "$ctx"' EXIT
echo "==> Сборка labagent и базового образа lab-base..."
# Без отметок о коммите и путях, с фиксированным mtime: иначе legacy Docker builder
# сбрасывает кэш lab-base и пересоздаёт диски всех сюжетов.
CGO_ENABLED=0 go build -buildvcs=false -trimpath -o "$ctx/labagent" ./platform/cmd/labagent
cp -r platform/guest/. "$ctx/"
find "$ctx" -exec touch -d '@0' {} +
docker build -q -t lab-base -f "$ctx/base.Dockerfile" "$ctx" >/dev/null
# Крошечный кешируемый образ для mkfs.ext4: чтобы build-rootfs.sh не качал apk на каждом диске.
printf 'FROM alpine:3.22\nRUN apk add --no-cache -q e2fsprogs tar >/dev/null\n' | docker build -q -t lab-mkfs - >/dev/null

[ $# -gt 0 ] || set -- $(cd scenarios && ls -d */ | tr -d /)
total=$#
i=0
built_count=0
cached_count=0
for id in "$@"; do
  i=$((i + 1))
  dir=scenarios/$id
  [ -f "$dir/image/Dockerfile" ] || { echo "нет сюжета $id" >&2; exit 1; }
  [ -d "$dir/service/vendor" ] || (cd "$dir/service" && go mod tidy && go mod vendor)
  echo "==> [$i/$total] Сборка образа $id..."
  docker build -q -t "lab-$id" -f "$dir/image/Dockerfile" "$dir" >/dev/null
  disk=.data/images/$id.ext4
  built=$(docker image inspect -f '{{.Id}}' "lab-$id")
  if [ -f "$disk" ] && [ "$(cat "$disk.image" 2>/dev/null)" = "$built" ]; then
    echo "    $id: образ не менялся"
    cached_count=$((cached_count + 1))
    continue
  fi
  echo "==> [$i/$total] Создание диска $disk..."
  platform/guest/build-rootfs.sh "lab-$id" "$disk" 2G
  echo "$built" > "$disk.image"
  built_count=$((built_count + 1))
done
echo "==> Образы готовы (создано дисков: $built_count, без изменений: $cached_count)"
