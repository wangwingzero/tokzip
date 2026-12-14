import hashlib
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


INSTALLER = Path(__file__).with_name("install-server.sh")
SHELL = shutil.which("sh") if os.name != "nt" else str(
    Path(os.environ.get("PROGRAMFILES", "C:/Program Files")) / "Git/usr/bin/sh.exe"
)
ASSET = "tokzip-server-linux-amd64"


class InstallerTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="tokzip-test-")
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.systemd = self.root / "etc/systemd/system/tokzip-server.service"
        self.openrc = self.root / "etc/init.d/tokzip-server"
        self.binary = self.root / "opt/tokzip/tokzip-server"
        for folder in ("tmp", "etc/systemd/system", "etc/init.d", "proc/net", "proc/77/fd"):
            (self.root / folder).mkdir(parents=True)
        self.write("proc/meminfo", "MemTotal: 1048576 kB\n")
        self.write("proc/self/cgroup", "0::/\n")
        self.write("proc/net/tcp", "0: 0100007F:480B 00000000:0000 0A 0 0 0 0 0 4321\n")
        self.write("proc/77/fd/3", "socket:[4321]\n")
        mocks = '''PATH="$PWD/mock:/usr/bin:/bin"
readlink() { read -r target < "$1"; echo "$target"; }
id() { echo 0; }
uname() { if [ "$1" = -m ]; then echo x86_64; else echo Linux; fi; }
sleep() { :; }
openssl() { if [ "$1" = rand ]; then printf "%064d\\n" 0; else echo fingerprint=abcd; fi; }
wget() { exit 90; }
curl() { while [ "$1" != -o ]; do shift; done; cp "assets/${3##*/}" "$2"; }
systemctl() { mock_init systemctl "$@"; }
mock_init() {
action="$*"
echo "$action" >> calls
[ "$action" != "${FAIL_INIT:-}" ] || return 1
case "$action" in
    'rc-service tokzip-server status'|'systemctl is-active --quiet tokzip-server') [ -f started ] || return 3 ;;
    'systemctl daemon-reload') cp etc/systemd/system/tokzip-server.service loaded-unit ;;
    'rc-service tokzip-server start'|'rc-service tokzip-server restart'|'systemctl restart tokzip-server')
        : > started
        ln -f "${MOCK_BIN:-opt/tokzip/tokzip-server}" proc/77/exe ;;
esac
}
'''
        self.write("mock/supervise-daemon", ":\n", True)
        for name in ("rc-service", "rc-update"):
            self.write("mock/" + name, mocks + 'mock_init "${0##*/}" "$@"\n', True)
        self.asset()
        script = INSTALLER.read_text(encoding="utf-8")
        for prefix in ("/opt/tokzip", "/proc", "/sys/fs/cgroup", "/etc/systemd/system",
                       "/etc/init.d", "/run/systemd/system", "/tmp/tokzip-install."):
            script = script.replace(prefix, "${PWD}" + prefix)
        self.write("fixture.sh", mocks + script)

    def write(self, name, text, executable=False):
        path = self.root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes((("#!/bin/sh\n" if executable else "") + text).encode())
        if executable:
            path.chmod(0o755)
        return path

    def asset(self, version="test", flags="-max-inner-mb int\n  -no-downlink-gzip"):
        path = self.write("assets/" + ASSET, f'''case "$1" in
    -version) echo "tokzip-server {version}" ;;
    -h) echo '  {flags}' >&2 ;;
    -gen-cert) touch "$3" "$5"; echo CERT_SHA256=abcd ;;
    *) exit 91 ;;
esac
''', True)
        self.write("assets/SHA256SUMS.txt", f"{hashlib.sha256(path.read_bytes()).hexdigest()}  {ASSET}\n")

    def install(self, *args, failure=False, **env):
        result = subprocess.run([SHELL, "fixture.sh", *args], cwd=self.root, text=True,
                                capture_output=True, env={**os.environ, **env}, timeout=180)
        output = result.stdout + result.stderr
        self.assertEqual(result.returncode == 0, not failure, output)
        if failure:
            self.assertNotIn("Installation Complete", output)
        return output

    def test_openrc_nested_v2_minimum_and_micro_boundary(self):
        self.write("proc/self/cgroup", "0::/lxc/tokzip\n")
        self.write("sys/fs/cgroup/memory.max", "max\n")
        self.write("sys/fs/cgroup/lxc/memory.max", f"{160 << 20}\n")
        self.write("sys/fs/cgroup/lxc/tokzip/memory.max", "max\n")
        self.install()
        text = self.openrc.read_text()
        for value in ('GOMEMLIMIT="32MiB"', 'GOGC="50"', 'GOMAXPROCS="1"',
                      '-cache-mb 8 -cache-ttl 4h -max-recipes 16 -max-reconstruct 1 -max-inner-mb 8 -no-downlink-gzip'):
            self.assertIn(value, text)

    def test_systemd_v1_low_mem_boundary(self):
        (self.root / "run/systemd/system").mkdir(parents=True)
        self.write("sys/fs/cgroup/memory/memory.limit_in_bytes", f"{224 << 20}\n")
        self.install()
        text = self.systemd.read_text()
        for value in ("GOMEMLIMIT=68MiB", "GOGC=35", "GOMAXPROCS=1",
                      "-cache-mb 32 -cache-ttl 4h -max-recipes 64 -max-reconstruct 1 -max-inner-mb 24"):
            self.assertIn(value, text)
        self.assertNotIn("-no-downlink-gzip", text)

    def test_meminfo_minimum_and_explicit_selection(self):
        self.write("proc/meminfo", "MemTotal: 131072 kB\n")
        self.write("sys/fs/cgroup/memory.max", f"{512 << 20}\n")
        self.install()
        self.assertIn("-cache-mb 8 ", self.openrc.read_text())
        self.install("--low-mem")
        text = self.openrc.read_text()
        self.assertIn("-cache-mb 32 ", text)
        self.assertNotIn("-no-downlink-gzip", text)
        self.assertEqual(text.count("GOMEMLIMIT"), 1)

    def test_standard_install_and_incompatible_options(self):
        self.write("sys/fs/cgroup/memory.max", f"{(224 << 20) + 1}\n")
        self.install()
        self.assertNotIn("GOMEMLIMIT", self.openrc.read_text())
        self.install("--micro", "--low-mem", failure=True)

    def test_custom_directory_upgrade_preserves_openrc(self):
        bindir = "opt/private"
        root_path = self.root.as_posix()
        if os.name == "nt":
            root_path = "/" + root_path[0].lower() + root_path[2:]
        self.install("--install-dir", root_path + "/" + bindir, "--micro",
                     "--listen", "127.0.0.1:18443", "--allowed-domains", "example.test",
                     "--upstream-proxy", "127.0.0.1:1234", MOCK_BIN=bindir + "/tokzip-server")
        before = self.openrc.read_bytes()
        self.asset("new")
        self.install("--version", "v2", MOCK_BIN=bindir + "/tokzip-server")
        self.assertEqual(before, self.openrc.read_bytes())
        self.assertIn("tokzip-server new", (self.root / bindir / "tokzip-server").read_text())
        self.assertFalse(self.binary.exists())

    def test_legacy_unit_and_selective_override(self):
        (self.root / "run/systemd/system").mkdir(parents=True)
        self.install("--listen", "127.0.0.1:18443", "--allowed-domains", "example.test")
        legacy = self.systemd.read_text().replace("ExecStart=", "Environment=GOGC=35\nExecStart=")
        legacy = legacy.replace(" -allowed-domains", " -max-reconstruct 2 -allowed-domains")
        self.systemd.write_bytes(legacy.encode())
        self.write("proc/meminfo", "MemTotal: 131072 kB\n")
        self.install("--version", "v2")
        self.assertEqual(self.systemd.read_bytes(), legacy.encode())
        self.install("--micro", "--upstream-proxy", "127.0.0.1:1234")
        text = self.systemd.read_text()
        self.assertIn("-listen 127.0.0.1:18443", text)
        self.assertIn("-allowed-domains example.test", text)
        self.assertIn("-upstream-proxy 127.0.0.1:1234", text)
        self.assertNotIn("-max-reconstruct 2", text)
        self.assertEqual(text.count("GOGC="), 1)

    def test_old_release_rejected_before_replacing_binary_or_unit(self):
        self.install("--micro")
        before = self.binary.read_bytes(), self.openrc.read_bytes()
        self.asset("old", "-listen string")
        output = self.install("--version", "v1", failure=True)
        self.assertIn("-max-inner-mb", output)
        self.assertEqual(before, (self.binary.read_bytes(), self.openrc.read_bytes()))

    def test_openrc_enable_error_is_fatal(self):
        self.install(failure=True, FAIL_INIT="rc-update add tokzip-server default")

    def test_failed_upgrade_restores_previous_files(self):
        self.install("--low-mem")
        before = self.binary.read_bytes(), self.openrc.read_bytes()
        self.asset("new")
        self.install("--micro", failure=True, FAIL_INIT="rc-service tokzip-server restart")
        self.assertEqual(before, (self.binary.read_bytes(), self.openrc.read_bytes()))

    def test_systemd_rollback_reloads_old_unit_before_restart(self):
        (self.root / "run/systemd/system").mkdir(parents=True)
        self.install("--low-mem")
        before = self.systemd.read_bytes()
        self.write("calls", "")
        output = self.install("--micro", "--listen", "127.0.0.1:18444", failure=True)
        self.assertEqual(before, self.systemd.read_bytes())
        self.assertEqual(before, (self.root / "loaded-unit").read_bytes())
        calls = (self.root / "calls").read_text().splitlines()
        self.assertEqual(calls[-2:], ["systemctl daemon-reload", "systemctl restart tokzip-server"])
        self.assertIn("verify service status", output)

    def test_systemd_rollback_reload_failure_does_not_restart_stale_unit(self):
        (self.root / "run/systemd/system").mkdir(parents=True)
        self.install()
        self.write("calls", "")
        output = self.install("--micro", failure=True, FAIL_INIT="systemctl daemon-reload")
        calls = (self.root / "calls").read_text().splitlines()
        self.assertEqual(calls.count("systemctl daemon-reload"), 2)
        self.assertNotIn("systemctl restart tokzip-server", calls)
        self.assertIn("Rollback daemon-reload failed", output)

    def test_inactive_service_is_not_enabled_or_started_by_upgrade(self):
        (self.root / "run/systemd/system").mkdir(parents=True)
        self.install()
        (self.root / "started").unlink()
        self.write("calls", "")
        output = self.install("--micro")
        self.assertNotIn("Installation Complete", output)
        self.assertNotIn("enable", (self.root / "calls").read_text())
        self.assertFalse((self.root / "started").exists())
        self.assertEqual(self.systemd.read_bytes(), (self.root / "loaded-unit").read_bytes())

    def test_openrc_unknown_state_aborts_and_inactive_upgrade_stays_stopped(self):
        self.install()
        before = self.binary.read_bytes(), self.openrc.read_bytes()
        self.asset("new")
        self.install("--micro", failure=True, FAIL_INIT="rc-service tokzip-server status")
        self.assertEqual(before, (self.binary.read_bytes(), self.openrc.read_bytes()))
        (self.root / "started").unlink()
        self.write("calls", "")
        output = self.install("--micro")
        self.assertIn("service left inactive", output)
        self.assertEqual((self.root / "calls").read_text().splitlines(), ["rc-service tokzip-server status"])

    def test_missing_new_boolean_rejected_on_fresh_install(self):
        self.asset("old", "-max-inner-mb int")
        self.assertIn("-no-downlink-gzip", self.install("--micro", failure=True))
        self.assertFalse(self.binary.exists())
        self.assertFalse(self.openrc.exists())

    def test_unrecognized_existing_unit_is_not_replaced(self):
        (self.root / "run/systemd/system").mkdir(parents=True)
        self.systemd.write_bytes(b"[Service]\nExecStart=/custom-wrapper\n")
        self.install(failure=True)
        self.assertEqual(self.systemd.read_bytes(), b"[Service]\nExecStart=/custom-wrapper\n")
        self.assertFalse(self.binary.exists())

    def test_active_without_owned_listener_is_not_ready(self):
        (self.root / "run/systemd/system").mkdir(parents=True)
        self.write("proc/77/fd/3", "socket:[1234]\n")
        self.install(failure=True)


if __name__ == "__main__":
    unittest.main()
