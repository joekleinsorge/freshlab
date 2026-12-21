"""Cover the weekly trim and orphan-ticket behavior approved for Freshlab."""

from datetime import datetime, timezone
import json
from pathlib import Path
import runpy
import unittest

ROOT = Path(__file__).resolve().parents[2]
MAINTENANCE = runpy.run_path(str(ROOT / 'system/longhorn/files/storage-maintenance.py'))
# Narrow excerpts of the December 21 Longhorn API: a mounted claim and a snapshot-only claim.
FIXTURE = json.loads((Path(__file__).parent / 'fixtures/longhorn-storage-maintenance.json').read_text())
NOW = datetime(2026, 12, 21, 18, 35, tzinfo=timezone.utc)
ORPHAN = 'snapshot-controller-239b863e-fbf9-47b3-81b2-8682046725d2'


class LonghornStorageMaintenanceTest(unittest.TestCase):
    def test_trim_accepts_workload_mount_but_not_snapshot_attachment(self):
        candidate = MAINTENANCE['trim_candidate']
        mounted = FIXTURE['romm-resources-pvc']
        snapshot_only = FIXTURE['volsync-src-frigate-media-cache']
        self.assertTrue(candidate(mounted['volume'], mounted['attachment']))
        self.assertFalse(candidate(snapshot_only['volume'], snapshot_only['attachment']))

    def test_trim_blocks_the_running_engine_before_the_snapshot_safety_fix(self):
        mounted = FIXTURE['romm-resources-pvc']
        self.assertFalse(MAINTENANCE['patched_engine'](mounted['volume'], mounted['engine']))

    def test_cleanup_removes_only_the_orphan_and_tests_the_attachment_version(self):
        mounted = FIXTURE['romm-resources-pvc']
        attachment, engine = mounted['attachment'], mounted['engine']
        patch = MAINTENANCE['orphan_patch'](attachment, engine, engine['status']['snapshots'], NOW)
        path = '/spec/attachmentTickets/' + ORPHAN
        self.assertEqual(patch, [
            {'op': 'test', 'path': '/metadata/resourceVersion', 'value': attachment['metadata']['resourceVersion']},
            {'op': 'test', 'path': path, 'value': attachment['spec']['attachmentTickets'][ORPHAN]},
            {'op': 'remove', 'path': path},
        ])

    def test_cleanup_keeps_a_ticket_when_its_snapshot_is_still_present(self):
        mounted = FIXTURE['romm-resources-pvc']
        attachment, engine = mounted['attachment'], mounted['engine']
        known = {ORPHAN.removeprefix('snapshot-controller-')}
        self.assertEqual(MAINTENANCE['orphan_patch'](attachment, engine, known, NOW), [])


if __name__ == '__main__':
    unittest.main()
