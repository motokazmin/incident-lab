#!/usr/bin/env bash
# Запускает полигон локально: готовит недостающее и стартует сервер на http://127.0.0.1:8090.
# Использование: run.sh [--build]. С --build пересобирает образы и веб, даже если они уже есть.
# Прежний сервер этого проекта останавливается вместе со всеми стендами.
# Остановка: Ctrl+C, виртуалки стендов умирают вместе с сервером.
set -euo pipefail
cd "$(dirname "$0")/.."

build=
case "${1:-}" in
  "") ;;
  --build) build=1 ;;
  *) echo "использование: $0 [--build]" >&2; exit 2 ;;
esac

if [ ! -r /dev/kvm ] || [ ! -w /dev/kvm ]; then
  echo "нет доступа к /dev/kvm: проверь виртуализацию и членство в группе kvm" >&2
  exit 1
fi
for cmd in go ss; do
  command -v "$cmd" >/dev/null 2>&1 || {
    echo "не найдена утилита '$cmd' (запустите scripts/check-env.sh для диагностики)" >&2
    exit 1
  }
done

total_scenarios=0
stale=()
for dir in scenarios/*/; do
  total_scenarios=$((total_scenarios + 1))
  id=$(basename "$dir")
  disk=".data/images/$id.ext4"
  stamp="$disk.image"
  if [ ! -f "$disk" ] || [ ! -f "$stamp" ]; then
    stale+=("$id")
    continue
  fi
  # В образ сюжета попадают его подкаталоги (image/, service/, заглушки) и обвязка гостя.
  if [ -n "$(find "$dir" -mindepth 2 -type f -newer "$stamp" -print -quit 2>/dev/null)" ] ||
     [ -n "$(find platform/guest platform/cmd/labagent -type f -newer "$stamp" -print -quit 2>/dev/null)" ]; then
    stale+=("$id")
  fi
done
web_stale=
if [ ! -f web/dist/index.html ] ||
   [ -n "$(find web/src web/index.html web/package.json -type f -newer web/dist/index.html -print -quit 2>/dev/null)" ]; then
  web_stale=1
fi
if [ -n "$build" ] || [ ${#stale[@]} -gt 0 ]; then
  command -v docker >/dev/null 2>&1 || {
    echo "не найден 'docker' для сборки образов (запустите scripts/check-env.sh)" >&2
    exit 1
  }
  docker info >/dev/null 2>&1 || {
    echo "Docker daemon недоступен или нет прав: запустите docker и проверьте членство в группе docker (sudo usermod -aG docker \$USER)" >&2
    exit 1
  }
fi
if [ -n "$build$web_stale" ]; then
  command -v npm >/dev/null 2>&1 || {
    echo "не найден 'npm' для сборки веб-интерфейса (запустите scripts/check-env.sh)" >&2
    exit 1
  }
fi

# Прежний сервер останавливаем: второй очистил бы .data/run и удалил диски стендов первого.
# Его виртуалки умирают вместе с ним. Чужой процесс на порту не трогаем.
if ss -ltnH 'sport = :8090' | grep -q .; then
  pid=$(ss -ltnpH 'sport = :8090' | grep -o 'pid=[0-9]*' | head -n 1 | cut -d= -f2 || true)
  if [ -z "$pid" ] || [ "$(cat "/proc/$pid/comm" 2>/dev/null)" != server ] ||
     [ "$(readlink "/proc/$pid/cwd" 2>/dev/null)" != "$(pwd -P)" ]; then
    echo "порт 8090 занят другим процессом${pid:+ (pid $pid)}, останови его сам" >&2
    exit 1
  fi
  echo "останавливаю прежний сервер, pid $pid: его стенды будут уничтожены"
  kill "$pid"
  for _ in $(seq 1 50); do
    ss -ltnH 'sport = :8090' | grep -q . || break
    sleep 0.1
  done
  if ss -ltnH 'sport = :8090' | grep -q .; then
    echo "прежний сервер не остановился за 5 секунд, pid $pid" >&2
    exit 1
  fi
fi

[ -x .data/fc/firecracker ] && [ -f .data/fc/vmlinux ] || scripts/setup-firecracker.sh

if [ -n "$build" ]; then
  echo "==> Принудительная пересборка всех $total_scenarios сюжетов (--build)"
  scripts/build-images.sh
elif [ ${#stale[@]} -gt 0 ]; then
  fresh=$((total_scenarios - ${#stale[@]}))
  echo "==> Диски сюжетов: актуально $fresh, обновим ${#stale[@]} (${stale[*]})"
  scripts/build-images.sh "${stale[@]}"
else
  echo "==> Все $total_scenarios дисков сюжетов актуальны, сборка образов пропущена"
fi

if [ -n "$build$web_stale" ]; then
  echo "==> Сборка веб-интерфейса..."
  if [ -n "$build" ] || [ ! -d web/node_modules ] || [ web/package-lock.json -nt web/node_modules ]; then
    (cd web && npm ci && npm run build)
  else
    (cd web && npm run build)
  fi
else
  echo "==> Веб-интерфейс актуален, сборка пропущена"
fi

exec go run ./platform/cmd/server
