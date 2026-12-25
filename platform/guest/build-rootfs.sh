#!/usr/bin/env bash
# Превращает docker-образ в ext4-диск. Использование: build-rootfs.sh <образ> <файл.ext4> [размер]
# mkfs идёт в контейнере от root, иначе владельцы файлов в образе потеряются.
set -euo pipefail
image=$1; out=$(realpath -m "$2"); size=${3:-2G}
mkdir -p "$(dirname "$out")"
cid=$(docker create "$image" /bin/true)
trap 'docker rm -f "$cid" >/dev/null' EXIT
if docker image inspect lab-mkfs >/dev/null 2>&1; then
  mkfs_img=lab-mkfs
  apk_step=""
else
  mkfs_img=alpine:3.22
  apk_step="apk add --no-cache -q e2fsprogs tar >/dev/null && "
fi
docker export "$cid" | docker run -i --rm -v "$(dirname "$out"):/out" "$mkfs_img" sh -euc "
  ${apk_step}mkdir /r && tar -xpf - -C /r --numeric-owner
  mkfs.ext4 -q -F -L labroot -d /r /out/$(basename "$out").tmp $size
  chown $(id -u):$(id -g) /out/$(basename "$out").tmp
  mv /out/$(basename "$out").tmp /out/$(basename "$out")
"
echo "    готов диск $out ($(du -h "$out" | cut -f1) на диске, образ $size)"
