import datetime as dt
import http.client
import io
import socket
import urllib.error
import json
import runpy
import tempfile
import unittest
from pathlib import Path
from unittest import mock

ROOT = Path(__file__).resolve().parents[2]
module = runpy.run_path(str(ROOT / "scripts/monitor-nodes.py"))
issues = module["issues"]
freshness = module["freshness"]
main = module["main"]
NOW = dt.datetime(2026, 12, 16, 12, 0, tzinfo=dt.timezone.utc)
BASE = [NOW]
WATCHDOG = ("cluster-watchdog.yml", 45 * 60, "completed")
SMOKE = ("cluster-smoke.yml", 2 * 3600, "created")


def run(workflow, minutes_ago, status="completed", conclusion="success", branch="main",
        event="schedule"):
    stamp = (BASE[0] - dt.timedelta(minutes=minutes_ago)).isoformat().replace("+00:00", "Z")
    return dict(path=".github/workflows/" + workflow, head_branch=branch, event=event,
                status=status, conclusion=conclusion, created_at=stamp, updated_at=stamp)


class NodeMonitorTest(unittest.TestCase):
    def setUp(self):
        self.good = dict(read_error=False, healthy=True, errors=0, warning=0, temp=48,
                         boot="one", drive="disk", unsafe=19)

    def test_counter_is_relative_to_same_drive(self):
        self.assertEqual(issues(self.good, None), [])
        self.assertEqual(issues(dict(self.good, drive="other", unsafe=20), self.good), [])
        self.assertEqual(issues(dict(self.good, unsafe=20, boot="two"), self.good),
                         ["reboot", "unsafe shutdown count increased"])

    def test_unavailable_and_degraded(self):
        self.assertEqual(issues({"error": "offline"}, self.good), ["offline"])
        self.assertEqual(issues(dict(self.good, errors=1, temp=70), self.good),
                         ["SMART warning", "hot disk"])


class FreshnessTest(unittest.TestCase):
    """45 minute completed watchdog, two hour created smoke, API failure."""
    silent_watchdog = ["no scheduled run completed in 45 minutes"]
    silent_smoke = ["no scheduled run created in 120 minutes"]

    def test_fresh(self):
        self.assertEqual(freshness([run("cluster-watchdog.yml", 20)], NOW, *WATCHDOG), [])
        self.assertEqual(freshness([run("cluster-smoke.yml", 100, status="queued", conclusion=None)],
                                   NOW, *SMOKE), [])

    def test_late(self):
        self.assertEqual(freshness([run("cluster-watchdog.yml", 50)], NOW, *WATCHDOG),
                         self.silent_watchdog)
        self.assertEqual(freshness([run("cluster-smoke.yml", 125)], NOW, *SMOKE), self.silent_smoke)

    def test_missing(self):
        self.assertEqual(freshness([], NOW, *WATCHDOG), self.silent_watchdog)
        self.assertEqual(freshness([], NOW, *SMOKE), self.silent_smoke)

    def test_red_health_is_not_silence(self):
        failed = run("cluster-watchdog.yml", 10, conclusion="failure")
        self.assertEqual(freshness([failed], NOW, *WATCHDOG), [])

    def test_cancelled_or_running_watchdog_is_not_a_completed_attempt(self):
        runs = [run("cluster-watchdog.yml", 5, conclusion="cancelled"),
                run("cluster-watchdog.yml", 4, status="in_progress", conclusion=None)]
        self.assertEqual(freshness(runs, NOW, *WATCHDOG), self.silent_watchdog)

    def test_cancelled_smoke_still_proves_creation(self):
        self.assertEqual(freshness([run("cluster-smoke.yml", 30, conclusion="cancelled")],
                                   NOW, *SMOKE), [])

    def test_untrusted_records_do_not_count(self):
        runs = [run("cluster-watchdog.yml", 5, branch="feature"),
                run("cluster-watchdog.yml", 5, event="workflow_dispatch"),
                run("cluster-smoke.yml", 5),
                run("cluster-watchdog.yml", -60)]
        self.assertEqual(freshness(runs, NOW, *WATCHDOG), self.silent_watchdog)

    def test_naive_timestamp_does_not_raise(self):
        record = dict(run("cluster-watchdog.yml", 5), updated_at="2026-12-16T11:55:00")
        self.assertEqual(freshness([record], NOW, *WATCHDOG), self.silent_watchdog)

    def test_unavailable_is_not_silence(self):
        self.assertEqual(freshness(None, NOW, *WATCHDOG), ["GitHub Actions data unavailable"])


class FetchTest(unittest.TestCase):
    """API failures must map to None (unavailable), never to an exception or to silence."""
    fetch = staticmethod(module["fetch_runs"])

    class Response:
        def __init__(self, body):
            self.body = body

        def __enter__(self):
            return self

        def __exit__(self, *exc):
            return False

        def read(self, limit=-1):
            self.limits.append(limit)
            return self.body[:limit]

        limits = []

    def read_with(self, outcome):
        opener = mock.Mock(side_effect=outcome) if isinstance(outcome, BaseException) \
            else mock.Mock(return_value=self.Response(outcome))
        with mock.patch.object(module["urllib"].request, "urlopen", opener):
            return self.fetch("owner/repo", "cluster-watchdog.yml"), opener

    @staticmethod
    def oversized():
        pad = " " * (module["MAX_BODY"] + 1)
        return ('{"workflow_runs": []' + pad + "}").encode()

    def test_body_read_is_bounded(self):
        self.Response.limits.clear()
        self.assertIsNone(self.read_with(self.oversized())[0])
        self.assertEqual(self.Response.limits, [module["MAX_BODY"] + 1])

    def test_failures_are_unavailable(self):
        for outcome in (urllib.error.HTTPError("u", 403, "rate limited", {}, None),
                        http.client.IncompleteRead(b"x"), http.client.BadStatusLine("x"),
                        socket.timeout("slow"), self.oversized(), b"<html>", b"{}",
                        b'{"workflow_runs": null}'):
            with self.subTest(outcome=repr(outcome)[:40]):
                self.assertIsNone(self.read_with(outcome)[0])

    def test_request_is_public_and_filtered(self):
        runs, opener = self.read_with(json.dumps({"workflow_runs": []}).encode())
        self.assertEqual(runs, [])
        request = opener.call_args[0][0]
        self.assertIn("branch=main&event=schedule", request.full_url)
        self.assertIn("/actions/workflows/cluster-watchdog.yml/runs", request.full_url)
        self.assertNotIn("authorization", {k.lower() for k in request.headers})
        self.assertEqual(opener.call_args[1]["timeout"], 10)


class MainTest(unittest.TestCase):
    """deduplicate local notifications and report recovery."""

    def setUp(self):
        BASE[0] = dt.datetime.now(dt.timezone.utc)
        self.addCleanup(BASE.__setitem__, 0, NOW)

    def tick(self, state, runs):
        sample = {"error": "SSH or SMART unavailable"}
        notes = []
        argv = ["monitor", "metal0=10.0.0.1", "--state", str(state), "--notify",
                "--github-repo", "owner/repo"]
        with mock.patch("sys.argv", argv), \
                mock.patch.dict(main.__globals__, sample=lambda pair: dict(sample)), \
                mock.patch.dict(main.__globals__, fetch_runs=lambda repo, wf: runs[wf]), \
                mock.patch.object(main.__globals__["subprocess"], "run",
                                  side_effect=lambda cmd, **kw: notes.append(cmd[-1])), \
                mock.patch("sys.stdout", new=io.StringIO()):
            main()
        return notes

    def test_alert_once_then_recovery(self):
        fresh = {"cluster-watchdog.yml": [run("cluster-watchdog.yml", 5)],
                 "cluster-smoke.yml": [run("cluster-smoke.yml", 5)]}
        silent = dict(fresh, **{"cluster-watchdog.yml": []})
        with tempfile.TemporaryDirectory() as tmp:
            first = self.tick(Path(tmp), fresh)
            self.assertEqual(len(first), 1)
            self.assertNotIn("github", first[0])
            self.assertEqual(self.tick(Path(tmp), fresh), [])
            alert = self.tick(Path(tmp), silent)
            self.assertEqual(len(alert), 1)
            self.assertIn("github watchdog no scheduled run completed in 45 minutes", alert[0])
            self.assertEqual(self.tick(Path(tmp), silent), [])
            self.assertEqual(self.tick(Path(tmp), fresh), ["github watchdog checks normal"])


if __name__ == "__main__":
    unittest.main()
