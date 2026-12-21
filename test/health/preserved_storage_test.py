"""The three-node recovery leaves the old recording archive intact and out of service."""
from pathlib import Path
import runpy
import unittest

ROOT = Path(__file__).resolve().parents[2]
assess_volume_health = runpy.run_path(str(ROOT / 'scripts/check-cluster-state.py'))['assess_volume_health']
CLAIM = 'frigate-media-restore-20261003'
VOLUME = 'pvc-9c4ef657-d951-439b-8ca1-a29808406e36'


class PreservedStorageTest(unittest.TestCase):
    def setUp(self):
        # The detached historical Frigate claim observed during NODE-006.
        self.policy = {'preserved_offline_claims': [{'namespace': 'frigate', 'pvc': CLAIM}]}
        self.state = {'pvc': [
            {'metadata': {'namespace': 'frigate', 'name': CLAIM},
             'status': {'phase': 'Bound'}, 'spec': {'volumeName': VOLUME}}],
            'volumes.longhorn.io': [
                {'metadata': {'name': VOLUME},
                 'spec': {'nodeID': ''},
                 'status': {'state': 'detached', 'robustness': 'faulted',
                            'kubernetesStatus': {'namespace': 'frigate', 'pvcName': CLAIM}}}],
            'pods': []}

    def failures(self):
        return assess_volume_health(self.state, self.policy)

    def test_only_a_listed_archive_can_be_faulted(self):
        self.assertEqual(self.failures(), [])
        self.policy['preserved_offline_claims'].clear()
        self.assertEqual(self.failures(), [f'Longhorn volume frigate/{CLAIM}: detached and faulted'])

    def test_a_new_pod_reference_revokes_the_offline_exception(self):
        self.state['pods'].append({'metadata': {'namespace': 'frigate', 'name': 'frigate-0'},
                                   'status': {'phase': 'Pending'},
                                   'spec': {'volumes': [{'name': 'media',
                                                        'persistentVolumeClaim': {'claimName': CLAIM}}]}})
        self.assertIn(f'Preserved PVC frigate/{CLAIM}: now in use; return it to the active storage policy',
                      self.failures())

    def test_a_removed_archive_is_not_healthy(self):
        self.state['pvc'].clear()
        self.assertIn(f'Preserved PVC frigate/{CLAIM}: bound Longhorn volume is missing', self.failures())
