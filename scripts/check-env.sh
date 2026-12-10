#!/usr/bin/env bash
# Проверяет окружение для установки и запуска incident-lab.
# Использование: check-env.sh [--runtime]
#   --runtime  проверить только зависимости для запуска уже собранного стенда
set -euo pipefail

mode=full
case "${1:-}" in
  "") ;;
  --runtime) mode=runtime ;;
  *) echo "использование: $0 [--runtime]" >&2; exit 2 ;;
esac

errors=0
warnings=0

ok()   { printf '[OK]   %s\n' "$1"; }
warn() { printf '[WARN] %s\n' "$1"; warnings=$((warnings + 1)); }
fail() { printf '[FAIL] %s\n' "$1" >&2; errors=$((errors + 1)); }

# 1. ОС и архитектура
os=$(uname -s)
arch=$(uname -m)
if [ "$os" = Linux ] && [ "$arch" = x86_64 ]; then
  ok "Платформа: $os $arch"
else
  fail "Платформа $os $arch не поддерживается: нужен Linux x86_64 (для Firecracker и гостевого ядра)."
fi

# 2. /dev/kvm
if [ ! -e /dev/kvm ]; then
  fail "Не найден /dev/kvm: включите аппаратную виртуализацию (VT-x / AMD-V) в BIOS/UEFI или nested KVM в ВМ."
elif [ ! -r /dev/kvm ] || [ ! -w /dev/kvm ]; then
  fail "Нет прав на чтение и запись /dev/kvm: выполните 'sudo usermod -aG kvm $USER' и перелогиньтесь."
else
  ok "Доступ к /dev/kvm есть"
fi

# 3. Утилиты
need_cmds=(go ss)
if [ "$mode" = full ]; then
  need_cmds+=(docker node npm curl tar sha256sum)
fi

for cmd in "${need_cmds[@]}"; do
  if command -v "$cmd" >/dev/null 2>&1; then
    ok "Найдена утилита: $cmd"
  else
    case "$cmd" in
      ss) fail "Не найдена утилита 'ss' (установите пакет iproute2)." ;;
      *)  fail "Не найдена утилита '$cmd'." ;;
    esac
  fi
done

# 4. Версия Go
if command -v go >/dev/null 2>&1; then
  go_ver=$(GOTOOLCHAIN=local go env GOVERSION 2>/dev/null || GOTOOLCHAIN=local go version | awk '{print $3}')
  # Выделяем major.minor из строки вида go1.26.0
  go_mm=$(printf '%s' "$go_ver" | sed -n 's/^go\([0-9]*\)\.\([0-9]*\).*/\1.\2/p')
  go_major=${go_mm%%.*}
  go_minor=${go_mm#*.}
  if [ -n "$go_major" ] && [ -n "$go_minor" ]; then
    if [ "$go_major" -lt 1 ] || { [ "$go_major" -eq 1 ] && [ "$go_minor" -lt 21 ]; }; then
      fail "Версия Go $go_ver устарела: нужен Go 1.26+ (или 1.21+ с GOTOOLCHAIN=auto)."
    elif [ "$go_major" -eq 1 ] && [ "$go_minor" -lt 26 ]; then
      warn "Установлен $go_ver: проект использует go 1.26.0, при сборке Go автоматически скачает нужный тулчейн (нужен доступ к сети)."
    else
      ok "Версия Go: $go_ver"
    fi
  fi
fi

if [ "$mode" = full ]; then
  # 5. Версия Node.js
  if command -v node >/dev/null 2>&1; then
    node_ver=$(node -v)
    node_major=${node_ver#v}
    node_major=${node_major%%.*}
    if [ -n "$node_major" ] && [ "$node_major" -lt 20 ]; then
      fail "Версия Node.js $node_ver устарела: для сборки веб-интерфейса (Vite 7) нужен Node.js 20+."
    else
      ok "Версия Node.js: $node_ver"
    fi
  fi

  # 6. Docker daemon
  if command -v docker >/dev/null 2>&1; then
    if docker info >/dev/null 2>&1; then
      ok "Docker daemon доступен"
    else
      fail "Docker daemon не отвечает или не хватает прав: запустите 'sudo systemctl start docker' и добавьте пользователя в группу docker ('sudo usermod -aG docker $USER')."
    fi
  fi

  # 7. Свободное место на диске (рекомендуется >= 10 ГБ)
  avail_kb=$(df -Pk . | awk 'NR==2 {print $4}')
  if [ -n "$avail_kb" ] && [ "$avail_kb" -lt $((10 * 1024 * 1024)) ]; then
    avail_gb=$((avail_kb / 1024 / 1024))
    warn "Свободно ~${avail_gb} ГБ: для образов сюжетов, Docker-слоёв и зависимостей рекомендуется минимум 10–15 ГБ."
  else
    avail_gb=$((avail_kb / 1024 / 1024))
    ok "Свободное место на диске: ~${avail_gb} ГБ"
  fi
fi

if [ "$errors" -gt 0 ]; then
  printf '\nОбнаружено ошибок: %d. Исправьте их и повторите проверку.\n' "$errors" >&2
  exit 1
fi

if [ "$warnings" -gt 0 ]; then
  printf '\nПроверка пройдена с предупреждениями (%d).\n' "$warnings"
else
  printf '\nОкружение готово.\n'
fi
