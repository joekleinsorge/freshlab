import copy
import datetime as dt
import importlib.util
from pathlib import Path
import unittest

path = Path(__file__).resolve().parents[2] / 'scripts/check-cluster-state.py'
spec = importlib.util.spec_from_file_location('cluster_state', path)
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)


class ReliabilityTest(unittest.TestCase):
    def setUp(self):
        self.now = dt.datetime(2026, 10, 19, 18, tzinfo=dt.timezone.utc)
        self.policy = {'expected_nodes': ['metal1'], 'volumes': [
            {'namespace': 'app', 'pvc': 'data', 'backup_source': 'data', 'min_replicas': 2, 'max_backup_age_hours': 8}]}
        self.state = {
            'nodes': [{'metadata': {'name': 'metal1'}, 'status': {'conditions': [
                {'type': t, 'status': 'True' if t == 'Ready' else 'False'}
                for t in ['Ready', 'DiskPressure', 'MemoryPressure', 'PIDPressure']]}}],
            'pvc': [{'metadata': {'namespace': 'app', 'name': 'data'}, 'spec': {'volumeName': 'v'}, 'status': {'phase': 'Bound'}}],
            'volumes.longhorn.io': [{'metadata': {'name': 'v'}, 'spec': {'numberOfReplicas': 2}}],
            'replicas.longhorn.io': [{'spec': {'volumeName': 'v', 'nodeID': n, 'healthyAt': '2026-10-19T01:00:00Z'}} for n in ['metal1', 'metal2']],
            'replicationsources.volsync.backube': [{'metadata': {'namespace': 'app', 'name': 'data'}, 'spec': {'sourcePVC': 'data'},
                'status': {'lastSyncTime': '2026-10-19T13:00:00Z', 'latestMoverStatus': {'result': 'Successful'}}}],
            'snapshots.longhorn.io': [], 'engines.longhorn.io': []}

    def assess(self):
        return module.assess(self.state, self.policy, self.now)

    def test_healthy(self):
        self.assertEqual(self.assess(), [])

    def test_ready_node_with_disk_pressure_fails(self):
        self.state['nodes'][0]['status']['conditions'][1]['status'] = 'True'
        self.assertTrue(any('DiskPressure' in f for f in self.assess()))

    def test_one_healthy_copy_is_not_redundancy(self):
        self.state['replicas.longhorn.io'].pop()
        self.assertTrue(any('independent healthy' in f for f in self.assess()))

    def test_two_copies_on_same_node_fail(self):
        self.state['replicas.longhorn.io'][1]['spec']['nodeID'] = 'metal1'
        self.assertTrue(self.assess())

    def test_failed_replica_does_not_count(self):
        self.state['replicas.longhorn.io'][1]['spec']['failedAt'] = '2026-10-19T17:00:00Z'
        self.assertTrue(self.assess())

    def test_stale_missing_paused_and_wrong_source_backups_fail(self):
        healthy = copy.deepcopy(self.state)
        for mutation in ['stale', 'missing', 'paused', 'wrong']:
            self.state = copy.deepcopy(healthy)
            sources = self.state['replicationsources.volsync.backube']
            if mutation == 'stale': sources[0]['status']['lastSyncTime'] = '2026-10-18T00:00:00Z'
            if mutation == 'missing': sources.clear()
            if mutation == 'paused': sources[0]['spec']['paused'] = True
            if mutation == 'wrong': sources[0]['spec']['sourcePVC'] = 'retired-data'
            with self.subTest(mutation=mutation): self.assertTrue(self.assess())

    def test_snapshot_purge_error_is_reported(self):
        self.state['snapshots.longhorn.io'] = [{'metadata': {'name': 'stuck'}, 'spec': {'volume': 'v'}, 'status': {'error': 'engine upgrade incomplete'}}]
        self.assertTrue(any('upgrade incomplete' in f for f in self.assess()))

    def head_parent(self, running=True):
        image = 'longhorn-engine:v1.13.0'
        volume = self.state['volumes.longhorn.io'][0]
        volume['spec']['image'] = image
        volume['status'] = {'state': 'attached' if running else 'detached',
                            'robustness': 'healthy', 'currentImage': image}
        self.state['snapshots.longhorn.io'] = [{
            'metadata': {'name': 'parent', 'deletionTimestamp': '2026-10-19T17:00:00Z'},
            'spec': {'volume': 'v'}, 'status': {'markRemoved': True,
                'children': {'volume-head': True},
                'error': f'snapshot deletion delayed: volume engine e is upgrading from image  to {image}'}}]
        self.state['engines.longhorn.io'] = [{'metadata': {'name': 'e'},
            'spec': {'volumeName': 'v', 'image': image},
            'status': {'currentState': 'running' if running else 'stopped',
                       'currentImage': image if running else '',
                       'snapshots': {'parent': {'removed': True, 'children': {'volume-head': True}}}}}]

    def test_retained_head_parent_with_obsolete_upgrade_message(self):
        for running in [True, False]:
            with self.subTest(running=running):
                self.head_parent(running)
                self.assertEqual(self.assess(), [])

    def test_real_snapshot_failures_are_not_hidden_by_retained_parent(self):
        for mutation in ['upgrade', 'volume_upgrade', 'purge', 'not_removed', 'not_head_parent', 'unhealthy', 'different_error']:
            with self.subTest(mutation=mutation):
                self.head_parent()
                engine = self.state['engines.longhorn.io'][0]
                if mutation == 'upgrade': engine['status']['currentImage'] = 'old-engine'
                if mutation == 'volume_upgrade': self.state['volumes.longhorn.io'][0]['status']['currentImage'] = 'old-engine'
                if mutation == 'purge': engine['status']['purgeStatus'] = {'replica': {'error': 'I/O error'}}
                if mutation == 'not_removed': engine['status']['snapshots']['parent']['removed'] = False
                if mutation == 'not_head_parent': engine['status']['snapshots']['parent']['children'] = {'other': True}
                if mutation == 'unhealthy': self.state['volumes.longhorn.io'][0]['status']['robustness'] = 'degraded'
                if mutation == 'different_error': self.state['snapshots.longhorn.io'][0]['status']['error'] = 'I/O error'
                self.assertTrue(self.assess())

    def pending_on_detached(self):
        image = 'longhorn-engine:v1.13.0'
        volume = self.state['volumes.longhorn.io'][0]
        volume['spec']['image'] = image
        volume['status'] = {'state': 'detached', 'robustness': 'unknown', 'currentImage': image}
        # As seen on the scaled-to-zero arr volumes: not yet marked removed,
        # still the volume head's parent, engine stopped with no running image.
        self.state['snapshots.longhorn.io'] = [{
            'metadata': {'name': 'backup', 'deletionTimestamp': '2026-10-19T15:03:34Z'},
            'spec': {'volume': 'v'}, 'status': {'markRemoved': False,
                'children': {'volume-head': True},
                'error': f'snapshot deletion delayed: volume engine e is upgrading from image  to {image}'}}]
        self.state['engines.longhorn.io'] = [{'metadata': {'name': 'e'},
            'spec': {'volumeName': 'v', 'image': image},
            'status': {'currentState': 'stopped', 'currentImage': '', 'snapshots': {}}}]

    def test_backup_snapshot_deletion_waits_for_the_next_attach(self):
        self.pending_on_detached()
        self.assertEqual(self.assess(), [])

    def test_deferred_deletion_is_only_tolerated_while_it_can_still_finish(self):
        for mutation in ['older_than_backup_interval', 'attached', 'running_engine', 'image_mismatch',
                         'volume_upgrading', 'different_error', 'not_deleting']:
            with self.subTest(mutation=mutation):
                self.pending_on_detached()
                snapshot = self.state['snapshots.longhorn.io'][0]
                volume = self.state['volumes.longhorn.io'][0]
                engine = self.state['engines.longhorn.io'][0]
                if mutation == 'older_than_backup_interval': snapshot['metadata']['deletionTimestamp'] = '2026-10-19T09:00:00Z'
                if mutation == 'attached': volume['status']['state'] = 'attached'
                if mutation == 'running_engine': engine['status']['currentState'] = 'running'
                if mutation == 'image_mismatch': engine['spec']['image'] = 'longhorn-engine:v1.12.1'
                if mutation == 'volume_upgrading': volume['status']['currentImage'] = 'longhorn-engine:v1.12.1'
                if mutation == 'different_error': snapshot['status']['error'] = 'I/O error'
                if mutation == 'not_deleting': del snapshot['metadata']['deletionTimestamp']
                self.assertTrue(self.assess())

    def test_completed_manual_trigger_blocks_the_schedule(self):
        source = self.state['replicationsources.volsync.backube'][0]
        source['spec']['trigger'] = {'manual': 'once', 'schedule': '0 */6 * * *'}
        source['status']['lastManualSync'] = 'once'
        self.assertTrue(any('manual trigger blocks' in f for f in self.assess()))

    def test_retired_detached_volume_does_not_block_active_health(self):
        self.state['volumes.longhorn.io'].append({'metadata': {'name': 'retired'}, 'status': {'state': 'detached'}})
        self.state['snapshots.longhorn.io'] = [{'metadata': {'name': 'old'}, 'spec': {'volume': 'retired'}, 'status': {'error': 'engine not running'}}]
        self.assertEqual(self.assess(), [])


if __name__ == '__main__':
    unittest.main()
