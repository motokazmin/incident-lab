#!/usr/bin/env python3
"""PreToolUse (Antigravity): запреты проекта из .agents/guard.txt.
Строки: `bash: <regex>  # причина` или `path: <regex>  # причина`.
При совпадении возвращает {"decision": "deny", "reason": "..."} с кодом 0."""
import json
import os
import re
import sys


def main() -> None:
    try:
        ev = json.load(sys.stdin)
    except Exception:
        print(json.dumps({"decision": "ask"}))
        return

    tool = ev.get("toolCall") or {}
    args = tool.get("args") or {}
    cmd = str(args.get("CommandLine") or "").strip()
    is_yt_sandbox = bool(
        tool.get("name") == "run_command"
        and re.fullmatch(
            r"node\s+(?:/home/dhuan/pet-projects/backlab|\.\.)/promotion/yt-sandbox\.mjs(?:\s+[^;&|`$<>]+)?",
            cmd,
        )
    )
    default = {"decision": "ask" if (args.get("BypassSandbox") and not is_yt_sandbox) else "allow"}

    agents_dir = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    rules = os.path.join(agents_dir, "guard.txt")
    if not os.path.exists(rules):
        print(json.dumps(default))
        return

    target = {
        "bash": str(args.get("CommandLine") or ""),
        "path": str(args.get("Path") or ""),
    }

    with open(rules, encoding="utf-8") as fh:
        for raw in fh:
            line = raw.strip()
            if not line or line.startswith("#") or ":" not in line:
                continue
            kind, rest = line.split(":", 1)
            pattern, _, why = rest.partition("  #")
            kind, pattern = kind.strip(), pattern.strip()
            if kind in target and target[kind] and re.search(pattern, target[kind]):
                reason = (
                    f"Запрещено правилом проекта ({kind}: {pattern}): "
                    f"{why.strip() or 'см. .agents/guard.txt'}. "
                    "Нужно всё-таки сделать — спроси пользователя."
                )
                print(json.dumps({"decision": "deny", "reason": reason}, ensure_ascii=False))
                return

    print(json.dumps(default))


if __name__ == "__main__":
    main()
