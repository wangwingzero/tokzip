#!/usr/bin/env python3
"""Reproducible TokZip Protocol v2 benchmark runner (stdlib-only Python 3).

Runs the real Go protocol test suite in ./internal/protocol, enforces lossless
and deduplication invariants, and prints a reproducible Markdown summary table.

Exit codes:
  0  All tests and benchmark invariants passed.
  2  Go toolchain missing or `go test` failed.
  3  One or more deduplication / lossless invariants failed.
"""

from __future__ import annotations

import argparse
import json
import platform
import re
import shutil
import subprocess
import sys
import time
from dataclasses import asdict, dataclass
from pathlib import Path

TEST_PATTERN = (
    "^(TestMultiTurnFastCDCAndSlim"
    "|TestOversizedJPEGSlimming"
    "|TestRecipeSubsliceDeltaWithChangingPrefix)$"
)

RE_TURN1 = re.compile(
    r"Turn 1 \(satellite v2\): raw=(\d+) B -> wire=(\d+) B \(slimmed=(\d+)\)"
)
RE_TURN2 = re.compile(
    r"Turn 2 \(satellite v2\): raw=(\d+) B -> wire=(\d+) B "
    r"\(hit=(\d+), new=(\d+), delta=(true|false), hdrDedup=(true|false)\)"
)
RE_LOSSLESS = re.compile(
    r"Metered 100% lossless byte-for-byte verified \((\d+) bytes\)"
)
RE_JPEG = re.compile(
    r"JPEG slimming: raw=(\d+) B -> wire=(\d+) B \(origJPG=(\d+) B\)"
)
RE_SUBSLICE = re.compile(
    r"Subslice delta \(changed prefix\): raw=(\d+) B -> wire=(\d+) B "
    r"\(hit=(\d+) new=(\d+)\)"
)


@dataclass
class BenchRow:
    scenario: str
    raw_bytes: int
    wire_bytes: int
    saved_pct: float
    amplification: float
    notes: str


def fmt_bytes(num_bytes: int) -> str:
    return f"{num_bytes} B"


def fmt_amp(raw_b: int, wire_b: int) -> str:
    if wire_b <= 0:
        return "-"
    ratio = raw_b / wire_b
    if ratio >= 100:
        return f"{ratio:,.0f}x"
    return f"{ratio:.1f}x"


def detect_go_version(repo_dir: Path) -> str:
    try:
        res = subprocess.run(
            ["go", "version"],
            cwd=str(repo_dir),
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
            timeout=15,
            check=False,
        )
        return res.stdout.strip() or "unknown"
    except (OSError, subprocess.TimeoutExpired):
        return "unknown"


def parse_output(output: str) -> tuple[list[BenchRow], list[str], dict]:
    rows: list[BenchRow] = []
    failures: list[str] = []
    meta: dict = {}

    def add_row(scenario: str, raw_b: int, wire_b: int, notes: str) -> float:
        if raw_b <= 0 or wire_b <= 0:
            return 0.0
        saved_pct = (raw_b - wire_b) * 100.0 / raw_b
        rows.append(
            BenchRow(
                scenario=scenario,
                raw_bytes=raw_b,
                wire_bytes=wire_b,
                saved_pct=round(saved_pct, 4),
                amplification=round(raw_b / wire_b, 2),
                notes=notes,
            )
        )
        return saved_pct

    m1 = RE_TURN1.search(output)
    if not m1:
        failures.append("missing Turn 1 benchmark line")
    else:
        raw_b, wire_b, slimmed = map(int, m1.groups())
        saved_pct = add_row(
            "Turn 1 cold (satellite v2 + image slim)", raw_b, wire_b, f"slimmed={slimmed} imgs"
        )
        if saved_pct < 70.0 or slimmed < 1:
            failures.append(
                f"Turn 1 invariant failed: raw={raw_b}B wire={wire_b}B saved={saved_pct}% slimmed={slimmed}"
            )

    m2 = RE_TURN2.search(output)
    if not m2:
        failures.append("missing Turn 2 benchmark line")
    else:
        raw_b, wire_b, hit, new_c = map(int, m2.groups()[:4])
        delta = m2.group(5) == "true"
        hdr_dedup = m2.group(6) == "true"
        saved_pct = add_row(
            "Turn 2 warm (FastCDC + Recipe Delta + Header Dedup)", raw_b, wire_b,
            f"hit={hit}, new={new_c}, delta={delta}, hdrDedup={hdr_dedup}",
        )
        if not (delta and hdr_dedup and hit > 0 and saved_pct >= 99.0 and wire_b < 2048):
            failures.append(
                "Turn 2 invariant failed: "
                f"saved={saved_pct}% wire={wire_b}B hit={hit} delta={delta} hdrDedup={hdr_dedup}"
            )

    ms = RE_SUBSLICE.search(output)
    if not ms:
        failures.append("missing Subslice delta (changed prefix) benchmark line")
    else:
        raw_b, wire_b, hit, new_c = map(int, ms.groups())
        saved_pct = add_row(
            "Turn 2 lossless (mutated chunk #0 prefix, FindBestRun)", raw_b, wire_b,
            f"100% lossless, hit={hit}, new={new_c}",
        )
        if not (hit > 0 and saved_pct >= 99.0 and wire_b <= 25 * 1024):
            failures.append(
                f"Subslice delta invariant failed: saved={saved_pct:.2f}% hit={hit}"
            )

    mj = RE_JPEG.search(output)
    if not mj:
        failures.append("missing Oversized JPEG slimming benchmark line")
    else:
        raw_b, wire_b, orig_jpg_b = map(int, mj.groups())
        saved_pct = add_row(
            "Oversized JPEG slimming (inline image)", raw_b, wire_b, f"origJPG={fmt_bytes(orig_jpg_b)}"
        )
        if saved_pct <= 50.0 or orig_jpg_b <= 0:
            failures.append(f"JPEG slimming invariant failed: saved={saved_pct:.2f}%")

    ml = RE_LOSSLESS.search(output)
    if not ml:
        failures.append("missing Metered 100% lossless verification line")
    else:
        verified_bytes = int(ml.group(1))
        meta["lossless_verified_bytes"] = verified_bytes
        if verified_bytes <= 0:
            failures.append("lossless verified bytes must be > 0")
        elif m1 and verified_bytes != int(m1.group(1)):
            failures.append("lossless verified bytes differ from Turn 1 raw bytes")

    meta["checks_passed"] = not failures
    return rows, failures, meta


def fmt_pct(pct: float) -> str:
    if 99.99 <= pct < 100.0:
        return f"{pct:.4f}%"
    return f"{pct:.2f}%"


def render_markdown(
    rows: list[BenchRow],
    meta: dict,
    go_version: str,
    elapsed_sec: float,
) -> str:
    check_status = "- Benchmark checks: **FAIL** (incomplete evidence or failed invariants)"
    if meta.get("checks_passed"):
        check_status = (
            "- Byte-for-byte lossless check: **PASS** "
            f"(`{fmt_bytes(meta['lossless_verified_bytes'])}` verified via `bytes.Equal`)"
        )
    lines = [
        "### TokZip Protocol v2 Reproducible Benchmark",
        "",
        f"- Environment: `{platform.system()} {platform.machine()}` | `{go_version}` | elapsed `{elapsed_sec:.2f}s`",
        check_status,
        "",
        "| Scenario | Raw Payload | Wire Sent | Saved | Amplification | Details |",
        "| --- | ---: | ---: | ---: | ---: | --- |",
    ]
    for r in rows:
        lines.append(
            f"| {r.scenario} | {fmt_bytes(r.raw_bytes)} | {fmt_bytes(r.wire_bytes)} "
            f"| {fmt_pct(r.saved_pct)} | {fmt_amp(r.raw_bytes, r.wire_bytes)} | {r.notes} |"
        )
    return "\n".join(lines)


def main() -> int:
    if hasattr(sys.stdout, "reconfigure"):
        try:
            sys.stdout.reconfigure(encoding="utf-8", errors="replace")
            sys.stderr.reconfigure(encoding="utf-8", errors="replace")
        except Exception:
            pass

    parser = argparse.ArgumentParser(
        description="Run reproducible TokZip Protocol v2 deduplication benchmarks."
    )
    parser.add_argument(
        "--repo",
        type=Path,
        default=Path(__file__).resolve().parent.parent,
        help="Path to the tokzip repository root (default: auto-detected).",
    )
    parser.add_argument(
        "--json",
        action="store_true",
        dest="as_json",
        help="Emit machine-readable JSON instead of Markdown.",
    )
    parser.add_argument(
        "--raw",
        action="store_true",
        help="Also print raw `go test -v` output (to stderr with --json).",
    )
    args = parser.parse_args()

    repo_dir = args.repo.resolve()
    if not (repo_dir / "go.mod").is_file():
        print(f"ERROR: go.mod not found under {repo_dir}", file=sys.stderr)
        return 2

    if shutil.which("go") is None:
        print("ERROR: `go` toolchain not found in PATH.", file=sys.stderr)
        return 2

    go_version = detect_go_version(repo_dir)
    cmd = ["go", "test", "-v", "-count=1", "./internal/protocol", "-run", TEST_PATTERN]
    t0 = time.monotonic()
    res = subprocess.run(
        cmd,
        cwd=str(repo_dir),
        capture_output=True,
        text=True,
        encoding="utf-8",
        errors="replace",
        check=False,
    )
    elapsed = time.monotonic() - t0
    combined = res.stdout + ("\n" + res.stderr if res.stderr else "")

    if res.returncode != 0:
        print("ERROR: `go test` failed:", file=sys.stderr)
        print(combined, file=sys.stderr)
        return 2

    if args.raw:
        print(combined, file=sys.stderr if args.as_json else sys.stdout)

    rows, failures, meta = parse_output(combined)

    if args.as_json:
        payload = {
            "ok": meta["checks_passed"],
            "platform": f"{platform.system()} {platform.machine()}",
            "go_version": go_version,
            "elapsed_sec": round(elapsed, 3),
            "lossless_verified_bytes": meta.get("lossless_verified_bytes", 0),
            "rows": [asdict(r) for r in rows],
            "failures": failures,
        }
        print(json.dumps(payload, indent=2, ensure_ascii=False))
    else:
        print(render_markdown(rows, meta, go_version, elapsed))

    if failures:
        print("\nINVARIANT FAILURES:", file=sys.stderr)
        for item in failures:
            print(f"  - {item}", file=sys.stderr)
        return 3

    return 0


if __name__ == "__main__":
    sys.exit(main())
