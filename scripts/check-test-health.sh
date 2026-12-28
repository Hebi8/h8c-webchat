#!/usr/bin/env bash
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

exec python3 - <<'PY'
from pathlib import Path
import re
import subprocess
import sys

MAX_PROD_LINES = 1000
MAX_TEST_LINES = 850
MAX_GO_TEST_FUNC_LINES = 220
LEGACY_GO_TEST_FUNC_CAPS = {
    ("internal/daemon/server_test.go", "TestLoopbackSecurityHealthAuthWSAndSessions"): 223,
}
MAX_TIME_SLEEPS = 3
MAX_UNIX_LISTENS = 2

TICKET_TEST_RE = re.compile(
    r"^\s*func\s+(Test(?:B\d+|Issue\d*|Ticket\d*|Bug\d*|PR\d+|Fix\d+)[A-Za-z0-9_]*)\s*\("
)
GO_TEST_FUNC_RE = re.compile(r"^func\s+(Test[A-Za-z0-9_]*)\s*\(")
READ_FILE_SYNC_CALL_RE = re.compile(r"\breadFileSync\s*\(", re.DOTALL)
JS_SOURCE_EXT_RE = re.compile(r"\.(?:m?js|cjs)\b")
TIME_SLEEP_RE = re.compile(r"\btime\.Sleep\s*\(")
UNIX_LISTEN_RE = re.compile(r'\bnet\.Listen\s*\(\s*"unix"')
PARALLEL_RE = re.compile(r"\bt\.Parallel\s*\(")
MUTATE_ENV_RE = re.compile(r"\b(?:t|os)\.(?:Setenv|Unsetenv|Chdir)\s*\(")


def git_files():
    out = subprocess.check_output(
        ["git", "ls-files", "-co", "--exclude-standard", "-z"]
    )
    return sorted({p.decode("utf-8") for p in out.split(b"\0") if p})


def is_test_file(path: str) -> bool:
    return (
        path.endswith("_test.go")
        or path.endswith(".test.mjs")
        or path.endswith(".test.js")
    )


def is_prod_source(path: str) -> bool:
    if is_test_file(path) or path.startswith("extension/test/"):
        return False
    return path.endswith(".go") or path.endswith(".mjs") or path.endswith(".js")


def scrub_go(text: str, strip_strings: bool = True) -> str:
    """Scrub Go comments (and optionally string/raw-string/rune literals) while preserving newlines."""
    out: list[str] = []
    n = len(text)
    i = 0
    while i < n:
        ch = text[i]
        nxt = text[i + 1] if i + 1 < n else ""
        if ch == "/" and nxt == "/":
            out.append("  ")
            i += 2
            while i < n and text[i] != "\n":
                out.append(" ")
                i += 1
        elif ch == "/" and nxt == "*":
            out.append("  ")
            i += 2
            while i < n:
                if text[i] == "*" and i + 1 < n and text[i + 1] == "/":
                    out.append("  ")
                    i += 2
                    break
                out.append("\n" if text[i] == "\n" else " ")
                i += 1
        elif ch == "`":
            out.append(" " if strip_strings else ch)
            i += 1
            while i < n:
                c = text[i]
                i += 1
                if c == "`":
                    out.append(" " if strip_strings else c)
                    break
                if strip_strings:
                    out.append("\n" if c == "\n" else " ")
                else:
                    out.append(c)
        elif ch in ('"', "'"):
            quote = ch
            out.append(" " if strip_strings else ch)
            i += 1
            while i < n:
                c = text[i]
                if c == "\\" and i + 1 < n:
                    if strip_strings:
                        out.append("  ")
                    else:
                        out.append(c)
                        out.append(text[i + 1])
                    i += 2
                    continue
                i += 1
                if c == quote:
                    out.append(" " if strip_strings else c)
                    break
                if strip_strings:
                    out.append("\n" if c == "\n" else " ")
                else:
                    out.append(c)
        else:
            out.append(ch)
            i += 1
    return "".join(out)


def strip_js_comments(text: str) -> str:
    """Strip JS // and /* */ comments while preserving string/template literals and newlines."""
    out: list[str] = []
    n = len(text)
    i = 0
    while i < n:
        ch = text[i]
        nxt = text[i + 1] if i + 1 < n else ""
        if ch == "/" and nxt == "/":
            out.append("  ")
            i += 2
            while i < n and text[i] != "\n":
                out.append(" ")
                i += 1
        elif ch == "/" and nxt == "*":
            out.append("  ")
            i += 2
            while i < n:
                if text[i] == "*" and i + 1 < n and text[i + 1] == "/":
                    out.append("  ")
                    i += 2
                    break
                out.append("\n" if text[i] == "\n" else " ")
                i += 1
        elif ch in ('"', "'", "`"):
            quote = ch
            out.append(ch)
            i += 1
            while i < n:
                c = text[i]
                if c == "\\" and i + 1 < n:
                    out.append(c)
                    out.append(text[i + 1])
                    i += 2
                    continue
                out.append(c)
                i += 1
                if c == quote:
                    break
        else:
            out.append(ch)
            i += 1
    return "".join(out)


def extract_balanced_parens(text: str, open_idx: int) -> str:
    """Return substring inside balanced parentheses starting at open_idx (which points to '(')."""
    n = len(text)
    depth = 0
    i = open_idx
    while i < n:
        ch = text[i]
        if ch in ('"', "'", "`"):
            quote = ch
            i += 1
            while i < n:
                if text[i] == "\\" and i + 1 < n:
                    i += 2
                    continue
                if text[i] == quote:
                    i += 1
                    break
                i += 1
            continue
        if ch == "(":
            depth += 1
        elif ch == ")":
            depth -= 1
            if depth == 0:
                return text[open_idx + 1 : i]
        i += 1
    return text[open_idx + 1 :]


def scan_go_test_functions(path: str, scrubbed_lines: list[str], errors: list[str]):
    n = len(scrubbed_lines)
    i = 0
    while i < n:
        line = scrubbed_lines[i]
        m_ticket = TICKET_TEST_RE.match(line)
        if m_ticket:
            errors.append(
                f"{path}:{i + 1}: ticket-named test {m_ticket.group(1)} is forbidden; name by behavior"
            )

        m_func = GO_TEST_FUNC_RE.match(line)
        if not m_func:
            i += 1
            continue

        func_name = m_func.group(1)
        start_idx = i
        depth = 0
        opened = False
        has_parallel = False
        has_env_mutation = False

        j = i
        while j < n:
            cur = scrubbed_lines[j]
            if PARALLEL_RE.search(cur):
                has_parallel = True
            if MUTATE_ENV_RE.search(cur):
                has_env_mutation = True
            for ch in cur:
                if ch == "{":
                    depth += 1
                    opened = True
                elif ch == "}":
                    depth -= 1
            if opened and depth == 0:
                break
            j += 1

        func_len = (j - start_idx) + 1
        func_cap = LEGACY_GO_TEST_FUNC_CAPS.get((path, func_name), MAX_GO_TEST_FUNC_LINES)
        if func_len > func_cap:
            errors.append(
                f"{path}:{start_idx + 1}: {func_name} is {func_len} lines (max {func_cap})"
            )
        if has_parallel and has_env_mutation:
            errors.append(
                f"{path}:{start_idx + 1}: {func_name} mixes t.Parallel() with Setenv/Chdir"
            )
        i = j + 1


def main() -> int:
    errors: list[str] = []
    time_sleeps = 0
    unix_listens = 0

    for rel in git_files():
        p = Path(rel)
        if not p.is_file() or p.is_symlink():
            continue

        is_ext_test_js = rel.startswith("extension/test/") and (
            rel.endswith(".js") or rel.endswith(".mjs")
        )
        if not (is_prod_source(rel) or is_test_file(rel) or is_ext_test_js):
            continue

        text = p.read_text(encoding="utf-8", errors="replace")
        lines = text.splitlines()
        line_count = len(lines)

        if is_prod_source(rel) and line_count > MAX_PROD_LINES:
            errors.append(
                f"{rel}: production file has {line_count} lines (max {MAX_PROD_LINES})"
            )

        if (is_test_file(rel) or is_ext_test_js) and line_count > MAX_TEST_LINES:
            errors.append(
                f"{rel}: test file has {line_count} lines (max {MAX_TEST_LINES})"
            )

        if rel.endswith("_test.go"):
            scrubbed_all = scrub_go(text, strip_strings=True)
            scrubbed_comments = scrub_go(text, strip_strings=False)
            scan_go_test_functions(rel, scrubbed_all.splitlines(), errors)
            time_sleeps += len(TIME_SLEEP_RE.findall(scrubbed_all))
            unix_listens += len(UNIX_LISTEN_RE.findall(scrubbed_comments))

        if is_ext_test_js:
            cleaned_js = strip_js_comments(text)
            for m in READ_FILE_SYNC_CALL_RE.finditer(cleaned_js):
                open_paren = m.end() - 1
                arg = extract_balanced_parens(cleaned_js, open_paren)
                if "manifest.json" in arg and not JS_SOURCE_EXT_RE.search(arg):
                    continue
                line_no = cleaned_js.count("\n", 0, m.start()) + 1
                errors.append(
                    f"{rel}:{line_no}: readFileSync in extension/test/ is only allowed for manifest.json (no JS/MJS source text scans)"
                )

    if time_sleeps > MAX_TIME_SLEEPS:
        errors.append(
            f"Go tests use time.Sleep {time_sleeps} times (ratchet max {MAX_TIME_SLEEPS})"
        )
    if unix_listens > MAX_UNIX_LISTENS:
        errors.append(
            f'Go tests use raw net.Listen("unix", ...) {unix_listens} times (ratchet max {MAX_UNIX_LISTENS})'
        )

    if errors:
        for err in errors:
            print(f"test-health: {err}", file=sys.stderr)
        return 1

    print(
        f"test-health: ok (time.Sleep={time_sleeps}/{MAX_TIME_SLEEPS}, unix_listen={unix_listens}/{MAX_UNIX_LISTENS})"
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
PY
