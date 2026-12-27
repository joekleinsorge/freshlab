"""Manifest validation rides out the network failures that turned main's
validation red on 2026-12-26 and 2026-12-27, without accepting anything it
never verified: raw.githubusercontent.com answering HTTP 503 to one pinned
schema download, and ECR Public refusing a shared runner address with
TOOMANYREQUESTS: Data limit exceeded."""

import http.server
import os
import shutil
import subprocess
import tempfile
import threading
import time
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parents[2]
DAY = 24 * 60 * 60
HAPROXY = "ecr-public.aws.com/docker/library/haproxy:3.3.10-alpine"
# crane's linux/amd64 digest for HAPROXY, read from ECR Public on 2026-12-27.
HAPROXY_DIGEST = "sha256:8d06d35ecface5d1ddd905830d2f62f6c29768886d08c606b048f5b31040c37b"
# crane v0.22.1's own output for each registry answer.
REGISTRY_REPLIES = {
    "rate-limited": (
        1,
        "",
        "2026/12/27 06:47:05 retrying GET https://ecr-public.aws.com/v2/docker/library/haproxy/manifests/3.3.10-alpine: TOOMANYREQUESTS: Data limit exceeded\n"
        "Error: GET https://ecr-public.aws.com/v2/docker/library/haproxy/manifests/3.3.10-alpine: TOOMANYREQUESTS: Data limit exceeded\n",
    ),
    "missing": (
        1,
        "",
        "Error: GET https://ecr-public.aws.com/v2/docker/library/haproxy/manifests/3.3.10-alpine: MANIFEST_UNKNOWN: Requested image not found\n",
    ),
    "found": (0, HAPROXY_DIGEST + "\n", ""),
}
CRD = """apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: workfloweventbindings.argoproj.io
spec:
  group: argoproj.io
  names:
    kind: WorkflowEventBinding
    plural: workfloweventbindings
  scope: Namespaced
"""


class SchemaDownloadTest(unittest.TestCase):
    def test_download_retries_a_503_from_the_schema_host(self):
        answers = [503, 503, 200]

        class Host(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                status = answers.pop(0)
                body = (CRD if status == 200 else "Service Unavailable").encode()
                self.send_response(status)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args):
                pass

        server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Host)
        self.addCleanup(server.server_close)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.shutdown)
        url = f"http://127.0.0.1:{server.server_port}/argoproj.io_workfloweventbindings.yaml"

        result = subprocess.run(
            ["ruby", "-e", "require ARGV.shift; print download(ARGV.shift)",
             str(ROOT / "scripts/render-manifests.rb"), url],
            capture_output=True, text=True, timeout=60,
        )

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, CRD)
        self.assertEqual(answers, [])


class RenderedImageRateLimitTest(unittest.TestCase):
    def setUp(self):
        self.scratch = Path(self.enterContext(tempfile.TemporaryDirectory()))
        (self.scratch / "scripts").mkdir()
        shutil.copy2(ROOT / "scripts/check-rendered-images", self.scratch / "scripts")
        chart = self.scratch / "apps/haproxy"
        (chart / "templates").mkdir(parents=True)
        (chart / "Chart.yaml").write_text("apiVersion: v2\nname: haproxy\nversion: 1.0.0\n")
        (chart / "templates/deployment.yaml").write_text(
            "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: haproxy\n"
            "spec:\n  template:\n    spec:\n      containers:\n"
            f"        - name: haproxy\n          image: {HAPROXY}\n"
        )
        (self.scratch / "platform").mkdir()
        (self.scratch / "system").mkdir()
        self.cache = self.scratch / "cache/rendered-images.tsv"

    def check(self, registry, verified_days_ago=None):
        stand_in = self.scratch / "bin/crane"
        stand_in.parent.mkdir(exist_ok=True)
        code, out, err = REGISTRY_REPLIES[registry]
        stand_in.write_text(
            "#!/usr/bin/env python3\nimport sys\n"
            f"sys.stdout.write({out!r})\nsys.stderr.write({err!r})\nsys.exit({code})\n"
        )
        stand_in.chmod(0o755)
        if verified_days_ago is not None:
            self.cache.parent.mkdir(exist_ok=True)
            verified_at = int(time.time()) - verified_days_ago * DAY
            self.cache.write_text(f"{HAPROXY}\t{HAPROXY_DIGEST}\t{verified_at}\n")
        env = {key: value for key, value in os.environ.items() if key != "GITHUB_ACTIONS"}
        return subprocess.run(
            [shutil.which("bash"), str(self.scratch / "scripts/check-rendered-images")],
            env={**env, "PATH": f"{stand_in.parent}{os.pathsep}{env['PATH']}",
                 "RENDERED_IMAGE_CACHE": str(self.cache)},
            capture_output=True, text=True, timeout=30,
        )

    def cached_rows(self):
        return [line.split("\t") for line in self.cache.read_text().splitlines()]

    def test_rate_limited_image_passes_on_a_digest_verified_this_week(self):
        result = self.check("rate-limited", verified_days_ago=2)

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(f"accepting its linux/amd64 digest {HAPROXY_DIGEST} verified 48 hours ago", result.stderr)
        rows = self.cached_rows()
        self.assertEqual([row[:2] for row in rows], [[HAPROXY, HAPROXY_DIGEST]])
        self.assertLessEqual(int(rows[0][2]), int(time.time()) - 2 * DAY,
                             "a cached verification must keep its original time, not be refreshed")

    def test_rate_limited_image_without_a_recent_verification_fails(self):
        for verified_days_ago in (None, 8):
            with self.subTest(verified_days_ago=verified_days_ago):
                self.cache.unlink(missing_ok=True)
                result = self.check("rate-limited", verified_days_ago)

                self.assertNotEqual(result.returncode, 0, result.stderr)
                self.assertIn(f"Image unavailable for linux/amd64: {HAPROXY}", result.stderr)

    def test_missing_image_fails_even_with_a_recent_verification(self):
        result = self.check("missing", verified_days_ago=1)

        self.assertNotEqual(result.returncode, 0, result.stderr)
        self.assertIn(f"Image unavailable for linux/amd64: {HAPROXY}", result.stderr)

    def test_resolved_image_is_recorded_for_later_runs(self):
        before = int(time.time())
        result = self.check("found")

        self.assertEqual(result.returncode, 0, result.stderr)
        [(reference, digest, verified_at)] = self.cached_rows()
        self.assertEqual((reference, digest), (HAPROXY, HAPROXY_DIGEST))
        self.assertGreaterEqual(int(verified_at), before)


if __name__ == "__main__":
    unittest.main()
