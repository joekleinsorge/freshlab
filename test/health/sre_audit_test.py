import json
from pathlib import Path
import runpy
import tempfile
import unittest

audit = runpy.run_path(str(Path(__file__).resolve().parents[2] / "scripts/sre-audit.py"))


class AuditTest(unittest.TestCase):
    def test_rw_requires_a_running_healthy_replica_and_matching_engine(self):
        volume = {"metadata": {"name": "v"}, "spec": {"numberOfReplicas": 2}, "status": {}}
        replicas = [{"metadata": {"name": name}, "spec": {"volumeName": "v", "nodeID": node,
                     "healthyAt": "t", "failedAt": failed}, "status": {"currentState": "running"}}
                    for name, node, failed in [("a", "n1", ""), ("b", "n2", "t"), ("c", "n3", "")]]
        engine = {"spec": {"volumeName": "v"}, "status": {"currentState": "running",
                  "replicaModeMap": {"a": "RW", "b": "RW", "c": "WO"}}}
        self.assertEqual(audit["volume_rows"]([volume], replicas, [engine])["v"]["rw_nodes"], ["n1"])
        engine["status"]["currentState"] = "stopped"
        self.assertFalse(audit["volume_rows"]([volume], replicas, [engine])["v"]["rw_nodes"])

    def test_usage_serializable_and_missing_distinct_from_zero(self):
        sample = audit["usage"]({"timestamp": "t", "containers": [
            {"usage": {"cpu": "5500000n", "memory": "1024Ki"}}]})
        self.assertEqual(json.loads(json.dumps(sample))["cpu_m"], 5.5)
        self.assertEqual(sample["memory_mib"], 1)
        self.assertIsNone(audit["usage"](None))

    def test_preserve_history_and_reject_incomplete_write(self):
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder) / "ledger.json"
            path.write_text('{"schema_version":1,"timeline":["original"]}')
            data = dict(nodes={}, volumes={}, ended_at="t")
            audit["record"](path, data)
            previous = path.read_text()
            self.assertEqual(json.loads(previous)["timeline"], ["original"])
            with self.assertRaises(ValueError):
                audit["record"](path, dict(data, bad=float("nan")))
            self.assertEqual(path.read_text(), previous)
