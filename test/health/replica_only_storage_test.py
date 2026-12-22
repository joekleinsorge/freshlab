"""Frigate's interim recordings must survive the loss of any one node.

The claim has no backup by design, so its only protection is a second
Longhorn copy on another node; a metal1 power-off must not stop recording.
"""
import datetime as dt
from pathlib import Path
import runpy
import unittest

ROOT = Path(__file__).resolve().parents[2]
assess = runpy.run_path(str(ROOT / 'scripts/check-cluster-state.py'))['assess']
VOLUME = 'pvc-1ba6512b-e8a3-4304-83c0-964304fced53'


class ReplicaOnlyStorageTest(unittest.TestCase):
    def setUp(self):
        self.now = dt.datetime(2026, 12, 22, 13, tzinfo=dt.timezone.utc)
        self.policy = {'expected_nodes': [], 'volumes': [], 'replica_only_volumes': [
            {'namespace': 'frigate', 'pvc': 'frigate-media-interim-replicated', 'min_replicas': 2}]}
        # The previous interim volume as read live on 2026-12-22: one copy, on
        # metal2, and no VolSync source.
        self.state = {
            'nodes': [],
            'pvc': [{'metadata': {'namespace': 'frigate', 'name': 'frigate-media-interim-replicated'},
                     'spec': {'volumeName': VOLUME}, 'status': {'phase': 'Bound'}}],
            'volumes.longhorn.io': [{'metadata': {'name': VOLUME}, 'spec': {'numberOfReplicas': 1}}],
            'replicas.longhorn.io': [{'spec': {'volumeName': VOLUME, 'nodeID': 'metal2',
                                               'healthyAt': '2026-12-22T06:28:07Z'}}],
            'replicationsources.volsync.backube': [], 'snapshots.longhorn.io': [], 'engines.longhorn.io': []}

    def test_single_copy_fails_the_policy(self):
        self.assertEqual(self.assess_failures(), [
            'PVC frigate/frigate-media-interim-replicated: configured replicas below policy minimum 2',
            'PVC frigate/frigate-media-interim-replicated: only 1 independent healthy replica(s), need 2'])

    def test_two_copies_on_separate_nodes_pass_without_a_backup(self):
        self.state['volumes.longhorn.io'][0]['spec']['numberOfReplicas'] = 2
        self.state['replicas.longhorn.io'].append(
            {'spec': {'volumeName': VOLUME, 'nodeID': 'metal1', 'healthyAt': '2026-12-22T12:40:00Z'}})
        self.assertEqual(self.assess_failures(), [])

    def assess_failures(self):
        return assess(self.state, self.policy, self.now)


if __name__ == '__main__':
    unittest.main()
