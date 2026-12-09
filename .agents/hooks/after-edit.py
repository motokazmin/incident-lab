#!/usr/bin/env python3
"""PostToolUse (Antigravity): проверка файла сразу после правки.
При ошибке возвращает {"overwriteResult": "..."} с кодом 0, иначе {}."""
import json
import os
import shutil
import subprocess
import sys


def find_tsconfig(path: str, root: str) -> str | None:
    cur = os.path.dirname(os.path.abspath(path))
    root_abs = os.path.abspath(root)
    while True:
        cfg = os.path.join(cur, "tsconfig.json")
        if os.path.exists(cfg):
            return cfg
        if cur == root_abs or os.path.dirname(cur) == cur:
            break
        cur = os.path.dirname(cur)
    return None


def main() -> None:
    try:
        ev = json.load(sys.stdin)
    except Exception:
        print("{}")
        return

    if ev.get("error"):
        print("{}")
        return

    tool = ev.get("toolCall") or {}
    args = tool.get("args") or {}
    path = str(args.get("Path") or "")
    if not path or not os.path.exists(path):
        print("{}")
        return

    ws = ev.get("workspacePaths") or []
    root = ws[0] if ws else ev.get("cwd") or os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
    d = os.path.dirname(os.path.abspath(path))
    ext = os.path.splitext(path)[1]

    cmds: list[tuple[list[str], str]] = []
    if ext == ".go":
        cmds.append((["go", "vet", "."], d))
    elif ext == ".py":
        cmds.append(([sys.executable, "-m", "py_compile", path], root))
        if shutil.which("ruff"):
            cmds.append((["ruff", "check", "--quiet", path], root))
    elif ext in (".ts", ".tsx"):
        cfg = find_tsconfig(path, root)
        if cfg:
            tsc_dir = os.path.dirname(cfg)
            tsc_bin = os.path.join(tsc_dir, "node_modules", ".bin", "tsc")
            if os.path.isfile(tsc_bin):
                cmds.append(([tsc_bin, "--noEmit", "-p", cfg], tsc_dir))

    for cmd, cwd in cmds:
        try:
            r = subprocess.run(cmd, cwd=cwd, capture_output=True, text=True, timeout=55)
        except (FileNotFoundError, subprocess.TimeoutExpired):
            continue
        if r.returncode != 0:
            out = (r.stdout + r.stderr)[-3000:].strip()
            msg = f"Файл сохранён, но проверка {' '.join(cmd)} после правки {path} не прошла:\n{out}"
            print(json.dumps({"overwriteResult": msg}, ensure_ascii=False))
            return

    print("{}")


if __name__ == "__main__":
    main()
