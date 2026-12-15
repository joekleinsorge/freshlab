"""Exercise the clone preparation without a running database or live PVC."""
from pathlib import Path
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).resolve().parents[2] / "system/argo-workflows-ops/files/check-postgres.sh"


class RestorePermissionsTest(unittest.TestCase):
    def test_dump_uses_stdout_and_preserves_errors(self):
        command = next(line for line in SCRIPT.read_text().splitlines() if line.startswith("pg_dump "))
        for code in (0, 7):
            stub = 'pg_dump() { [ "$*" = "--format=custom" ] || exit 8; echo private; return "$1"; }'
            stub = stub.replace('return "$1"', f'return {code}')
            result = subprocess.run(["sh", "-ec", stub + "\n" + command], capture_output=True)
            self.assertEqual(result.returncode, code)
            self.assertEqual(result.stdout, b"")

    def test_only_real_pg18_directory_is_prepared(self):
        prefix = SCRIPT.read_text().split("rm -f", 1)[0]
        with tempfile.TemporaryDirectory() as root:
            base = Path(root)
            data = base / "pgdata"
            data.mkdir()
            data.chmod(0o770)
            version = data / "PG_VERSION"
            version.write_text("17")
            def prepare(path):
                return subprocess.run(["sh", "-c", prefix.replace("/restore/pgdata", '"$1"'),
                                       "check", str(path)], capture_output=True).returncode

            self.assertNotEqual(prepare(data), 0)
            version.write_text("18")
            link = base / "link"
            link.symlink_to(data)
            self.assertNotEqual(prepare(link), 0)
            self.assertEqual(data.stat().st_mode & 0o777, 0o770)
            self.assertEqual(prepare(data), 0)
            self.assertEqual(data.stat().st_mode & 0o777, 0o700)
