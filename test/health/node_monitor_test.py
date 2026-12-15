import runpy
import unittest
from pathlib import Path

issues = runpy.run_path(str(Path(__file__).resolve().parents[2] / "scripts/monitor-nodes.py"))["issues"]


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


if __name__ == "__main__":
    unittest.main()
