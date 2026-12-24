import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parents[2]
PINNING = "check-image-pinning.sh"
PLAINTEXT = "check-plaintext-manifests"
RENDERED = "check-rendered-images"


class ManifestScannerTest(unittest.TestCase):
    """A scanner failure must never count as a clean CI manifest check."""

    def setUp(self):
        self.scratch = Path(self.enterContext(tempfile.TemporaryDirectory()))

    def check(self, script, **env):
        return subprocess.run(
            [shutil.which("bash"), str(script)],
            cwd=self.scratch,
            env={**os.environ, "FAIL_ON_UNPINNED_IMAGES": "true", **env},
            capture_output=True,
            text=True,
            timeout=10,
        )

    def assert_scan_failed(self, result, diagnostic):
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn(diagnostic, result.stderr)
        self.assertEqual(result.stdout, "")

    def test_missing_ripgrep_stops_all_three_checks(self):
        empty_path = self.scratch / "bin"
        empty_path.mkdir()
        for name in (PINNING, PLAINTEXT, RENDERED):
            with self.subTest(check=name):
                result = self.check(ROOT / "scripts" / name, PATH=str(empty_path))
                self.assert_scan_failed(result, "Missing required tool: rg")

    def test_unreadable_manifest_is_not_a_clean_text_scan(self):
        shutil.copyfile(ROOT / "apps/disney-alerts/deployment.yaml", self.scratch / "deployment.yaml")
        blocked = self.scratch / "excalidraw.yaml"
        shutil.copyfile(ROOT / "apps/excalidraw/deployment.yaml", blocked)
        self.addCleanup(blocked.chmod, 0o600)
        blocked.chmod(0o000)
        if os.access(blocked, os.R_OK):
            self.skipTest("requires an account that cannot bypass file permissions")

        for name, diagnostic in (
            (PINNING, "Image reference scan failed (ripgrep exit 2)"),
            (PLAINTEXT, "Plaintext manifest scan failed (ripgrep exit 2)"),
        ):
            with self.subTest(check=name):
                self.assert_scan_failed(self.check(ROOT / "scripts" / name), diagnostic)

    def test_failed_chart_discovery_stops_registry_verification(self):
        for name in ("apps", "platform", "scripts"):
            (self.scratch / name).mkdir()
        script = self.scratch / "scripts" / RENDERED
        shutil.copyfile(ROOT / "scripts" / RENDERED, script)

        self.assert_scan_failed(self.check(script), "Helm chart discovery failed (ripgrep exit 2)")


if __name__ == "__main__":
    unittest.main()
