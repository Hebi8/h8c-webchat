#!/usr/bin/env python3
"""Verify git commit author/committer metadata and trailers contain no AI assistant attribution."""

import re
import subprocess
import sys

AI_PATTERNS = [
    re.compile(r"\b(?:claude|anthropic|copilot|openai|codex|chatgpt|gemini|antigravity|cursor|windsurf|aider|devin)\b", re.I),
    re.compile(r"noreply@anthropic\.com", re.I),
    re.compile(r"users\.noreply\.github\.com.*bot", re.I),
]

TRAILER_RE = re.compile(r"^\s*(?:Co-authored-by|Signed-off-by|Reviewed-by|Generated-by)\s*:", re.I)


def check_commits(rev_range: str) -> int:
    fmt = "%H%x1f%an%x1f%ae%x1f%cn%x1f%ce%x1f%B%x1e"
    args = ["git", "log", f"--format={fmt}"]
    if rev_range:
        args.append(rev_range)
    else:
        args.append("--all")

    raw = subprocess.check_output(args).decode("utf-8", errors="replace")
    failed = False

    for entry in raw.split("\x1e"):
        entry = entry.strip("\n")
        if not entry:
            continue
        parts = entry.split("\x1f", 5)
        if len(parts) < 6:
            continue
        sha, an, ae, cn, ce, body = parts
        short_sha = sha[:12]

        for label, value in (
            ("author name", an),
            ("author email", ae),
            ("committer name", cn),
            ("committer email", ce),
        ):
            for pat in AI_PATTERNS:
                if pat.search(value):
                    print(f"attribution: {short_sha}: forbidden AI pattern in {label}: {value!r}", file=sys.stderr)
                    failed = True

        for line in body.splitlines():
            if TRAILER_RE.match(line):
                for pat in AI_PATTERNS:
                    if pat.search(line):
                        print(f"attribution: {short_sha}: forbidden AI trailer: {line.strip()!r}", file=sys.stderr)
                        failed = True

    if not failed:
        print("attribution: ok")
    return int(failed)


if __name__ == "__main__":
    rev = sys.argv[1] if len(sys.argv) > 1 else ""
    sys.exit(check_commits(rev))
