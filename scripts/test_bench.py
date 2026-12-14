import io
import json
import subprocess
import sys
import unittest
from contextlib import ExitStack, redirect_stderr, redirect_stdout
from pathlib import Path
from unittest.mock import patch

if __package__:
    from . import bench
else:
    import bench


OUTPUT = """    codec_test.go:150: Turn 1 (satellite v2): raw=10000001 B -> wire=3000000 B (slimmed=16)
    codec_test.go:174: Turn 2 (satellite v2): raw=10000064 B -> wire=1007 B (hit=393, new=1, delta=true, hdrDedup=true)
    codec_test.go:257: Metered 100% lossless byte-for-byte verified (10000001 bytes)
    codec_test.go:280: JPEG slimming: raw=2553818 B -> wire=164170 B (origJPG=1285310 B)
    codec_test.go:336: Subslice delta (changed prefix): raw=2620123 B -> wire=2002 B (hit=80 new=2)
"""


class BenchTest(unittest.TestCase):
    def run_cli(self, output, *flags):
        stdout, stderr = io.StringIO(), io.StringIO()
        results = [
            subprocess.CompletedProcess(["go", "version"], 0, "go version go1.24 linux/amd64\n", ""),
            subprocess.CompletedProcess(["go", "test"], 0, output, ""),
        ]
        with ExitStack() as stack:
            stack.enter_context(patch.object(sys, "argv", ["bench.py", *flags]))
            stack.enter_context(patch.object(bench.shutil, "which", return_value="go"))
            runner = stack.enter_context(patch.object(bench, "subprocess"))
            runner.run.side_effect = results
            stack.enter_context(redirect_stdout(stdout))
            stack.enter_context(redirect_stderr(stderr))
            status = bench.main()
        return status, stdout.getvalue(), stderr.getvalue()

    def test_version_timeout_does_not_abort_benchmark(self):
        timeout = subprocess.TimeoutExpired(["go", "version"], 15)
        with patch.object(bench.subprocess, "run", side_effect=timeout):
            self.assertEqual(bench.detect_go_version(Path.cwd()), "unknown")

    def test_json_preserves_exact_byte_counts_and_separates_raw_log(self):
        status, stdout, stderr = self.run_cli(OUTPUT, "--json", "--raw")
        self.assertEqual(status, 0, stderr)
        payload = json.loads(stdout)
        self.assertTrue(payload["ok"])
        self.assertEqual(payload["lossless_verified_bytes"], 10000001)
        self.assertEqual(
            [(row["raw_bytes"], row["wire_bytes"]) for row in payload["rows"]],
            [(10000001, 3000000), (10000064, 1007), (2620123, 2002), (2553818, 164170)],
        )
        self.assertEqual(payload["rows"][1]["saved_pct"], 99.9899)
        self.assertIn(OUTPUT, stderr)

    def test_markdown_requires_all_evidence_to_report_pass(self):
        status, stdout, stderr = self.run_cli(OUTPUT)
        self.assertEqual(status, 0, stderr)
        self.assertIn("**PASS**", stdout)
        self.assertIn("10000001 B", stdout)
        for line in OUTPUT.splitlines():
            with self.subTest(missing=line):
                status, stdout, stderr = self.run_cli(OUTPUT.replace(line, ""))
                self.assertEqual(status, 3)
                self.assertNotIn("**PASS**", stdout)
                self.assertIn("missing", stderr)

    def test_invalid_evidence_fails_without_rounding_into_a_pass(self):
        for original, invalid in [
            ("10000001 bytes", "0 bytes"),
            ("10000001 bytes", "10000000 bytes"),
            ("3000000 B", "3000001 B"),
            ("1007 B", "0 B"),
            ("1007 B", "2048 B"),
            ("164170 B", "0 B"),
            ("164170 B", "1276909 B"),
            ("2002 B", "0 B"),
            ("2002 B", "25601 B"),
        ]:
            with self.subTest(invalid=invalid):
                status, stdout, stderr = self.run_cli(OUTPUT.replace(original, invalid), "--json")
                self.assertEqual(status, 3)
                payload = json.loads(stdout)
                self.assertFalse(payload["ok"])
                self.assertEqual(len(payload["failures"]), 1, stderr)


if __name__ == "__main__":
    unittest.main()
