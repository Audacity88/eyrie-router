#!/usr/bin/env python3
"""Zero-dependency privacy, secret, and public-repo hygiene audit for eyrie-router."""

import json
import pathlib
import re
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
SKIP_DIRS = {".git", "node_modules", "dist", "bin"}
SELF_PATH = pathlib.Path(__file__).resolve()

SECRET_PATTERNS = [
    ("OpenAI/Stripe-style secret key", re.compile(r"\bsk-[A-Za-z0-9_-]{20,}\b")),
    ("Anthropic key", re.compile(r"\bsk-ant-[A-Za-z0-9_-]{20,}\b")),
    ("OpenRouter key", re.compile(r"\bsk-or-v1-[A-Za-z0-9]{20,}\b")),
    ("GitHub token", re.compile(r"\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b")),
    ("xAI key", re.compile(r"\bxai-[A-Za-z0-9]{20,}\b")),
    ("PEM private key", re.compile(r"-----BEGIN [A-Z ]*PRIVATE KEY-----")),
    ("Hardcoded Bearer token", re.compile(r"Bearer\s+[A-Za-z0-9._-]{24,}")),
]

FORBIDDEN_CASE_INSENSITIVE = [
    ("Superbuilders branding", re.compile(r"superbuilders", re.I)),
    ("Private repo name", re.compile(r"eyrie-private", re.I)),
    ("Internal org name", re.compile(r"eyriecommander", re.I)),
    ("Internal AFK worker ref", re.compile(r"workbench-afk", re.I)),
    ("Internal Jev ref", re.compile(r"\bjev\b", re.I)),
    ("Internal TFY ref", re.compile(r"\btfy\b", re.I)),
    ("TrueFoundry ref", re.compile(r"truefoundry", re.I)),
    ("Trilogy ref", re.compile(r"trilogy", re.I)),
    ("Private person name (natalie)", re.compile(r"\bnatalie\b", re.I)),
    ("Private person name (Patrick Skinner)", re.compile(r"patrick\s+skinner", re.I)),
    ("Private person name (Benjamin Hitov)", re.compile(r"benjamin\s+hitov", re.I)),
    ("Private macOS user path", re.compile(r"/Users/")),
    ("Personal email", re.compile(r"dangilles@gmail\.com", re.I)),
    ("Private Tailscale IP", re.compile(r"100\.103\.138")),
    ("Private host name (Mac-mini)", re.compile(r"Mac-mini", re.I)),
    ("Private local path (model-route)", re.compile(r"model-route", re.I)),
    ("Private local path (.zeroclaw/config.toml)", re.compile(r"\.zeroclaw/config\.toml", re.I)),
    ("Team call reference", re.compile(r"team-call-2026", re.I)),
    ("YAML visibility: team", re.compile(r"visibility:\s*team", re.I)),
]

FORBIDDEN_CASE_SENSITIVE = [
    ("Internal card code EXSB-", re.compile(r"\bEXSB-[A-Z0-9]+\b")),
    ("Internal card code FAC-", re.compile(r"\bFAC-[A-Z0-9]+\b")),
    ("Internal card code SPS-", re.compile(r"\bSPS-[A-Z0-9]+\b")),
    ("Internal card code PK-", re.compile(r"\bPK-[A-Z0-9]+\b")),
]


def iter_files(root: pathlib.Path):
    for p in sorted(root.rglob("*")):
        if any(part in SKIP_DIRS for part in p.parts):
            continue
        if p.is_file():
            yield p


def main() -> int:
    failures: list[str] = []
    scanned = 0

    for p in iter_files(ROOT):
        if p.resolve() == SELF_PATH:
            continue
        scanned += 1
        try:
            text = p.read_text(encoding="utf-8")
        except UnicodeDecodeError:
            continue
        rel = p.relative_to(ROOT).as_posix()

        for label, pat in SECRET_PATTERNS:
            for m in pat.finditer(text):
                line_no = text.count("\n", 0, m.start()) + 1
                failures.append(f"[SECRET] {rel}:{line_no}: {label}")

        for label, pat in FORBIDDEN_CASE_INSENSITIVE:
            for m in pat.finditer(text):
                line_no = text.count("\n", 0, m.start()) + 1
                failures.append(f"[FORBIDDEN] {rel}:{line_no}: {label} ({m.group(0)!r})")

        for label, pat in FORBIDDEN_CASE_SENSITIVE:
            for m in pat.finditer(text):
                line_no = text.count("\n", 0, m.start()) + 1
                failures.append(f"[CARD-CODE] {rel}:{line_no}: {label} ({m.group(0)!r})")

    lic = ROOT / "LICENSE"
    if not lic.exists():
        failures.append("[LICENSE] LICENSE file missing")
    else:
        lic_txt = lic.read_text(encoding="utf-8")
        if "MIT License" not in lic_txt or "Dan Gilles" not in lic_txt:
            failures.append("[LICENSE] LICENSE must be MIT License with Dan Gilles")

    seed = ROOT / "data/picker/observations.seed.jsonl"
    if not seed.exists():
        failures.append("[SEED] data/picker/observations.seed.jsonl missing")
    else:
        rows = [line for line in seed.read_text(encoding="utf-8").splitlines() if line.strip()]
        if len(rows) != 14:
            failures.append(f"[SEED] expected 14 seed opinions, found {len(rows)}")
        for idx, line in enumerate(rows, 1):
            try:
                d = json.loads(line)
            except json.JSONDecodeError as e:
                failures.append(f"[SEED] line {idx} invalid JSON: {e}")
                continue
            if d.get("visibility") != "public":
                failures.append(f"[SEED] line {idx} visibility={d.get('visibility')!r}, expected 'public'")
            author = d.get("source", {}).get("author", "")
            if author not in ("", "anonymous"):
                failures.append(f"[SEED] line {idx} author={author!r}, expected 'anonymous'")

    for jf in [
        "data/picker/catalog.json",
        "data/picker/benchmarks.json",
        "data/picker/local-candidates.json",
        "data/picker/catalog.stub.json",
    ]:
        jp = ROOT / jf
        if not jp.exists():
            failures.append(f"[DATA] {jf} missing")
        else:
            try:
                json.loads(jp.read_text(encoding="utf-8"))
            except json.JSONDecodeError as e:
                failures.append(f"[DATA] {jf} invalid JSON: {e}")

    if (ROOT / ".git").exists():
        remotes = subprocess.check_output(["git", "-C", str(ROOT), "remote", "-v"], text=True).strip()
        if remotes:
            failures.append(f"[GIT] remotes must be empty, found: {remotes}")
        status = subprocess.check_output(["git", "-C", str(ROOT), "status", "--porcelain"], text=True).strip()
        if status:
            failures.append(f"[GIT] working tree not clean:\n{status}")
        commits = subprocess.check_output(["git", "-C", str(ROOT), "rev-list", "--count", "HEAD"], text=True).strip()
        if commits != "1":
            failures.append(f"[GIT] expected 1 clean initial commit, found {commits}")

    print(f"Scanned {scanned} files in {ROOT}")
    if failures:
        print(f"AUDIT FAILED ({len(failures)} issues):")
        for f in failures[:50]:
            print("  -", f)
        if len(failures) > 50:
            print(f"  ... and {len(failures) - 50} more")
        return 1

    print("AUDIT PASSED: 0 secrets, 0 forbidden strings, 0 card codes, MIT LICENSE OK, 14 public seed opinions valid.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
