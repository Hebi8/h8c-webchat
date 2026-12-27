#!/bin/sh
set -eu
cd "$(git rev-parse --show-toplevel)"
exec python3 - <<'PY'
import hashlib
import os
from pathlib import Path
import re
import subprocess
import sys

digests = {
    "c15c3db3573aca169b30d81c", "45373079354e806bbff3a70a",
    "268077acde2556894d6e0dc9", "741fc71df1480225d28b1685",
    "2fed4ec83acfdc6302056c85", "87523b302561d32895b620eb",
    "1817760b9a5fb742063fa354", "c3e562960aeee7478f350186",
    "d052528d3f3b16ebd02c28a6",
}
local = Path(".local/privacy-denylist.txt")
denied = []
if local.exists():
    denied = [s.strip().lower() for s in local.read_text().splitlines()
              if s.strip() and not s.lstrip().startswith("#")]

home = re.compile(r"/(?:Users|home)/(<[^>]+>|[\w.-]+)")
placeholder = re.compile(r"alice|bob|user|you|runner|ubuntu|<[^>]+>|\.\.\.")
private_path = re.compile(r"/data/(?:services|self|codex|workFind|lo" r"dy)\b")
network = re.compile(r"100\.(?:6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.[0-9]{1,3}\.[0-9]{1,3}|[A-Za-z0-9_-]+\.ts\.net\b", re.I)
secret = re.compile(r"sk-[A-Za-z0-9]{20,}|ghp_[A-Za-z0-9]{20,}|gho_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|AKIA[0-9A-Z]{16}|__Secure-1PSID=[A-Za-z0-9._-]{16,}|cf_clearance=[A-Za-z0-9._-]{20,}|-----BEGIN (?:(?:RSA|OPENSSH|EC) (?:PRIVATE )?|PRIVATE )KEY-----")
host = re.compile(r"lo" r"dy|network_" r"delta|automation " r"wake|=== Current " r"Request ===|"
                  r"\[t" r"g:|\[Reac" r"tion\]|now" r"ledge-mem|\bn" r"mem\b", re.I)
tokens = re.compile(r"[A-Za-z0-9][A-Za-z0-9_-]{2,}")
checked = set()

def private_token(line):
    for match in tokens.finditer(line):
        word = match[0].lower()
        for token in [word, *re.split("[-_]", word)]:
            if token in checked:
                continue
            if hashlib.sha256(("hebi8-spine-privacy-v1:" + token).encode()).hexdigest()[:24] in digests:
                return True
            checked.add(token)
    return False

def violation(path, line):
    if any(not placeholder.fullmatch(m[1]) for m in home.finditer(line)) or private_path.search(line):
        return "private path"
    if path == "AGENTS.md":
        line = re.sub(r"100\.64\.0\.0/10\b", "", line)
    if network.search(line):
        return "private network"
    if secret.search(line):
        return "credential"
    if private_token(line):
        return "private identifier"
    if any(word in line.lower() for word in denied):
        return "local denylist"
    if path == "scripts/check-privacy.sh":
        return
    if path == ".gitignore" and line == ".lo" "dy/":
        return
    if host.search(line):
        return "private host/adapter reference"

def paths(*args):
    return {os.fsdecode(p) for p in subprocess.check_output(["git", *args, "-z"]).split(b"\0") if p}

tracked = paths("ls-files")
staged = paths("diff", "--cached", "--name-only", "--diff-filter=ACMRT")
untracked = paths("ls-files", "--others", "--exclude-standard")
failed = False

for path in sorted(tracked | staged | untracked):
    file = Path(path)
    data = file.read_bytes() if file.is_file() and not file.is_symlink() else b""
    versions = [("worktree", data)]
    if path in staged:
        blob = subprocess.check_output(["git", "show", ":" + path])
        if blob != data:
            versions.append(("index", blob))
    for source, raw in versions:
        if b"\0" in raw:
            continue
        for number, line in enumerate(raw.decode(errors="replace").splitlines(), 1):
            reason = violation(path, line)
            if reason:
                print(f"{path}:{number} ({source}): {reason}", file=sys.stderr)
                failed = True

# Scan full git history (commit messages + patch hunks across all refs) to ensure clean public history.
if subprocess.run(["git", "rev-parse", "--verify", "HEAD"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0:
    log_raw = subprocess.check_output(
        ["git", "log", "--all", "-p", "--no-ext-diff", "--format=format:===COMMIT %H===%n%s%n%b"],
    )
    commit = ""
    current_path = "<commit-message>"
    in_binary = False
    for number, line in enumerate(log_raw.decode(errors="replace").splitlines(), 1):
        if line.startswith("===COMMIT ") and line.endswith("==="):
            commit = line[10:-3][:12]
            current_path = "<commit-message>"
            in_binary = False
            continue
        if line.startswith("diff --git "):
            in_binary = False
            m = re.match(r"diff --git a/.* b/(.*)", line)
            current_path = m.group(1) if m else "<diff>"
            reason = violation(current_path, line)
            if reason:
                print(f"git-history:{commit}:{current_path} (line {number}): {reason}", file=sys.stderr)
                failed = True
            continue
        if line == "GIT binary patch" or line.startswith("Binary files "):
            in_binary = True
            continue
        if in_binary:
            if line == "":
                in_binary = False
            continue
        if line.startswith(("index ", "--- ", "+++ ", "@@ ", "new file mode ", "deleted file mode ", "old mode ", "new mode ", "similarity index ", "rename from ", "rename to ")):
            continue
        content = line[1:] if current_path != "<commit-message>" and line[:1] in "+- " else line
        reason = violation(current_path, content)
        if reason:
            print(f"git-history:{commit}:{current_path} (line {number}): {reason}", file=sys.stderr)
            failed = True

sys.exit(int(failed))
PY
