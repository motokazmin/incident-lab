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

docker_build() {
  local err
  if ! err=$(docker build -q "$@" 2>&1 >/dev/null); then
    echo "$err" >&2
    return 1
  fi
}

ctx=$(mktemp -d); trap 'rm -rf "$ctx"' EXIT
echo "==> Проверка labagent и базового образа lab-base..."
# Без отметок о коммите и путях, с фиксированным mtime: иначе legacy Docker builder
# сбрасывает кэш lab-base и пересоздаёт диски всех сюжетов.
CGO_ENABLED=0 go build -buildvcs=false -trimpath -o "$ctx/labagent" ./platform/cmd/labagent
cp -r platform/guest/. "$ctx/"
find "$ctx" -exec touch -d '@0' {} +
prev_base=$(docker image inspect -f '{{.Id}}' lab-base 2>/dev/null || true)
docker_build -t lab-base -f "$ctx/base.Dockerfile" "$ctx"
new_base=$(docker image inspect -f '{{.Id}}' lab-base)
if [ "$prev_base" = "$new_base" ]; then
  echo "    lab-base: без изменений (из кэша)"
else
  echo "    lab-base: обновлён"
fi
# Крошечный кешируемый образ для mkfs.ext4: собирается один раз, дальше не дёргает docker build.
if ! docker image inspect lab-mkfs >/dev/null 2>&1; then
  echo "==> Сборка вспомогательного образа lab-mkfs..."
  printf 'FROM alpine:3.22\nRUN apk add --no-cache -q e2fsprogs tar >/dev/null\n' | docker_build -t lab-mkfs -
fi

[ $# -gt 0 ] || set -- $(cd scenarios && ls -d */ | tr -d /)
total=$#
i=0
built_count=0
cached_count=0
for id in "$@"; do
  i=$((i + 1))
  dir=scenarios/$id
  [ -f "$dir/image/Dockerfile" ] || { echo "нет сюжета $id" >&2; exit 1; }
  [ ! -f "$dir/service/go.mod" ] || [ -d "$dir/service/vendor" ] || (cd "$dir/service" && go mod tidy && go mod vendor)
  echo "==> [$i/$total] Сборка образа $id..."
  docker_build -t "lab-$id" -f "$dir/image/Dockerfile" "$dir"
  disk=.data/images/$id.ext4
  built=$(docker image inspect -f '{{.Id}}' "lab-$id")
  if [ -f "$disk" ] && [ "$(cat "$disk.image" 2>/dev/null)" = "$built" ]; then
    echo "    $id: образ не менялся"
    touch "$disk.image"
    cached_count=$((cached_count + 1))
    continue
  fi
  echo "==> [$i/$total] Создание диска $disk..."
  platform/guest/build-rootfs.sh "lab-$id" "$disk" 2G
  echo "$built" > "$disk.image"
  built_count=$((built_count + 1))
done
echo "==> Образы готовы (создано дисков: $built_count, без изменений: $cached_count)"
