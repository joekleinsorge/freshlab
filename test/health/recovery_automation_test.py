import copy
import datetime as dt
import importlib.util
from pathlib import Path
import sqlite3
import subprocess
import tempfile
import unittest
from unittest import mock

ROOT = Path(__file__).resolve().parents[2]


def load(name, relative):
    spec = importlib.util.spec_from_file_location(name, ROOT / relative)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


health = load('health_run', 'scripts/check-health-run.py')
revisions = load('app_revisions', 'scripts/check-app-revisions.py')
restores = load('restore_drills', 'scripts/check-restore-drills.py')
storage = load('storage_device', 'scripts/check-storage-device.py')
drill = load('node_drill', 'scripts/node-maintenance-drill.py')
sqlite = load('sqlite_restore', 'system/argo-workflows-ops/files/check-sqlite.py')


class HealthGateTest(unittest.TestCase):
    now = dt.datetime(2026, 10, 25, 20, tzinfo=dt.timezone.utc)

    def run_result(self, ident=1, started='2026-10-25T19:00:00Z', conclusion='success', **extra):
        return dict(id=ident, run_started_at=started, conclusion=conclusion,
                    status='completed', head_branch='main', event='schedule', **extra)

    def test_newer_failure_cannot_hide_behind_success(self):
        runs = [self.run_result(), self.run_result(2, '2026-10-25T19:30:00Z', 'failure')]
        with self.assertRaisesRegex(ValueError, 'concluded failure'):
            health.assess(runs, self.now)

    def test_skipped_runs_do_not_replace_latest_real_result(self):
        skipped = self.run_result(3, '2026-10-25T19:45:00Z', 'skipped')
        self.assertEqual(health.assess([skipped, self.run_result()], self.now)['id'], 1)
        with self.assertRaisesRegex(ValueError, 'concluded failure'):
            health.assess([skipped, self.run_result(conclusion='failure')], self.now)
        with self.assertRaisesRegex(ValueError, 'stale or future-dated'):
            health.assess([skipped, self.run_result(started='2026-10-24T19:00:00Z')], self.now)
        with self.assertRaisesRegex(ValueError, 'No non-skipped'):
            health.assess([skipped], self.now)

    def test_latest_cancelled_run_blocks(self):
        with self.assertRaisesRegex(ValueError, 'cancelled'):
            health.assess([self.run_result(conclusion='cancelled')], self.now)

    def test_stale_future_and_missing_fail(self):
        for started in ('2026-10-24T19:00:00Z', '2026-10-26T19:00:00Z'):
            with self.subTest(started=started), self.assertRaises(ValueError):
                health.assess([self.run_result(started=started)], self.now)
        with self.assertRaises(ValueError):
            health.assess([], self.now)

    def test_running_or_untrusted_success_does_not_replace_completed_failure(self):
        for overrides in ({'status': 'in_progress'}, {'head_branch': 'feature'}, {'event': 'pull_request'}):
            newer = self.run_result(2, '2026-10-25T19:30:00Z')
            newer.update(overrides)
            with self.subTest(overrides=overrides), self.assertRaises(ValueError):
                health.assess([self.run_result(conclusion='failure'), newer], self.now)

    def test_latest_success_passes(self):
        runs = [self.run_result(conclusion='failure'), self.run_result(2, '2026-10-25T19:30:00Z')]
        self.assertEqual(health.assess(runs, self.now)['id'], 2)


class RevisionTest(unittest.TestCase):
    def setUp(self):
        self.sha = 'a' * 40
        self.app = {'metadata': {'name': 'mealie'}, 'spec': {'source': {
            'repoURL': revisions.REPOSITORY + '.git', 'targetRevision': 'main'}},
            'status': {'sync': {'status': 'Synced', 'revision': self.sha}, 'health': {'status': 'Healthy'}}}

    def test_synced_old_revision_fails(self):
        self.app['status']['sync']['revision'] = 'b' * 40
        self.assertTrue(revisions.assess([self.app], self.sha))

    def test_healthy_exact_revision_passes(self):
        self.assertEqual(revisions.assess([self.app], self.sha), [])

    def test_empty_or_unrelated_app_list_cannot_pass(self):
        self.assertTrue(revisions.assess([], self.sha))
        self.app['spec']['source']['repoURL'] = 'https://example.org/chart'
        self.assertTrue(revisions.assess([self.app], self.sha))

    def test_multi_source_revision_is_checked_at_its_own_index(self):
        source = self.app['spec'].pop('source')
        self.app['spec']['sources'] = [{'repoURL': 'https://example.org/charts'}, source]
        self.app['status']['sync']['revisions'] = ['1.0.0', self.sha]
        self.assertEqual(revisions.assess([self.app], self.sha), [])
        self.app['status']['sync']['revisions'][1] = 'b' * 40
        self.assertTrue(revisions.assess([self.app], self.sha))

    def test_failed_operation_blocks_even_when_health_is_green(self):
        self.app['status']['operationState'] = {'phase': 'Failed'}
        self.assertTrue(revisions.assess([self.app], self.sha))


class RestoreFreshnessTest(unittest.TestCase):
    def test_missing_cron_cannot_silently_remove_required_coverage(self):
        crons = [{'metadata': {'name': 'mealie', 'labels': {'freshlab.kleinsorge.dev/restore-drill': 'true'}}}]
        failures = restores.assess(crons, [], HealthGateTest.now, ['mealie', 'paperless'])
        self.assertIn('paperless: required CronWorkflow is missing', failures)

    def test_each_declared_drill_requires_its_own_success(self):
        now = HealthGateTest.now
        crons = [{'metadata': {'name': n, 'labels': {'freshlab.kleinsorge.dev/restore-drill': 'true'}}}
                 for n in ('mealie', 'paperless', 'immich')]
        runs = [{'metadata': {'creationTimestamp': '2026-10-25T18:00:00Z',
                             'labels': {'workflows.argoproj.io/cron-workflow': n}},
                 'status': {'phase': 'Succeeded', 'finishedAt': '2026-10-25T19:00:00Z'}} for n in ('mealie', 'paperless')]
        self.assertEqual(restores.assess(crons, runs, now), ['immich: has never run'])
        runs.append(copy.deepcopy(runs[0]))
        runs[-1]['metadata']['labels']['workflows.argoproj.io/cron-workflow'] = 'immich'
        self.assertEqual(restores.assess(crons, runs, now), [])
        runs[-1]['status']['phase'] = 'Failed'
        self.assertEqual(restores.assess(crons, runs, now), ['immich: latest run did not succeed'])


class StorageDeviceTest(unittest.TestCase):
    def topology(self, disk, uuid='storage', kind='part', filesystem='ext4'):
        return [{'name': '/dev/test1', 'type': kind, 'uuid': uuid, 'fstype': filesystem,
                 'children': [{'name': disk, 'type': 'disk'}]}]

    def test_partitions_on_one_disk_are_rejected(self):
        with self.assertRaisesRegex(ValueError, 'separate'):
            storage.assess(self.topology('/dev/nvme0n1', 'root'), self.topology('/dev/nvme0n1'), 'storage')

    def test_different_disk_and_expected_filesystem_pass(self):
        storage.assess(self.topology('/dev/nvme0n1', 'root'), self.topology('/dev/sda'), 'storage')

    def test_unknown_topology_uuid_or_filesystem_fail(self):
        for candidate in ([], self.topology('/dev/sda', 'wrong'), self.topology('/dev/sda', filesystem=None)):
            with self.subTest(candidate=candidate), self.assertRaises(ValueError):
                storage.assess(self.topology('/dev/nvme0n1', 'root'), candidate, 'storage')


class SqliteRestoreTest(unittest.TestCase):
    def paperless(self, root):
        with sqlite3.connect(root / 'db.sqlite3') as database:
            database.execute('CREATE TABLE auth_user (id INTEGER)')
            database.execute('CREATE TABLE documents_document (id INTEGER, filename TEXT)')
            database.execute("INSERT INTO documents_document VALUES (1, 'one.pdf')")

    def test_default_document_storage_filename_is_supported(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.paperless(root)
            with sqlite3.connect(root / 'db.sqlite3') as database:
                database.execute('UPDATE documents_document SET filename = NULL')
            original = root / 'media/documents/originals/0000001.pdf'
            original.parent.mkdir(parents=True)
            original.write_bytes(b'%PDF-test')
            sqlite.check(root, 'paperless')

    def test_missing_document_fails_even_when_sqlite_is_healthy(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.paperless(root)
            with self.assertRaisesRegex(ValueError, 'original is missing'):
                sqlite.check(root, 'paperless')
            original = root / 'media/documents/originals/one.pdf'
            original.parent.mkdir(parents=True)
            original.write_bytes(b'%PDF-test')
            sqlite.check(root, 'paperless')

    def test_document_path_cannot_escape_restored_media(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.paperless(root)
            with sqlite3.connect(root / 'db.sqlite3') as database:
                database.execute("UPDATE documents_document SET filename = '../../../db.sqlite3'")
            with self.assertRaises(ValueError):
                sqlite.check(root, 'paperless')

    def test_wrong_application_database_fails(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            with sqlite3.connect(root / 'db.sqlite3') as database:
                database.execute('CREATE TABLE unrelated (id INTEGER)')
            with self.assertRaisesRegex(ValueError, 'Missing application tables'):
                sqlite.check(root, 'paperless')


class NodeDrillTest(unittest.TestCase):
    def nodes(self):
        return [{'metadata': {'name': f'metal{i}', 'labels': {'node-role.kubernetes.io/control-plane': 'true'}},
                 'status': {'conditions': [{'type': p, 'status': 'True' if p == 'Ready' else 'False'}
                            for p in ('Ready', 'DiskPressure', 'MemoryPressure', 'PIDPressure')]}}
                for i in (1, 2, 3)]

    def test_maintains_two_surviving_control_plane_members(self):
        nodes = self.nodes()
        drill.preflight(nodes, 'metal1')
        with self.assertRaises(ValueError):
            drill.preflight(nodes[:2], 'metal1')

    def test_existing_cordon_blocks_a_second_drill(self):
        nodes = self.nodes()
        nodes[1]['spec'] = {'unschedulable': True}
        with self.assertRaises(ValueError):
            drill.preflight(nodes, 'metal1')

    def test_failed_drain_still_uncordons_the_node(self):
        def api(*args):
            if args[:2] == ('get', 'nodes'):
                import json
                return json.dumps({'items': self.nodes()})
            if args[:2] == ('get', 'pods'):
                return '{"items": []}'
            if args[0] == 'drain':
                raise subprocess.CalledProcessError(1, ['kubectl', *args])
            return ''
        with mock.patch('sys.argv', ['node-maintenance-drill.py', 'metal1', '--execute']), \
                mock.patch.object(drill, 'kubectl', side_effect=api) as calls, \
                mock.patch.object(drill.subprocess, 'run'):
            with self.assertRaises(subprocess.CalledProcessError):
                drill.main()
            calls.assert_any_call('uncordon', 'metal1')

    def test_default_mode_never_changes_a_node(self):
        import json
        with mock.patch('sys.argv', ['node-maintenance-drill.py', 'metal1']), \
                mock.patch.object(drill, 'kubectl', side_effect=[json.dumps({'items': self.nodes()}), '{"items": []}']) as calls, \
                mock.patch.object(drill.subprocess, 'run'):
            drill.main()
            self.assertTrue(all(call.args[0] == 'get' for call in calls.call_args_list))

    def test_terminating_movers_do_not_count_as_backup_load(self):
        pod = {'metadata': {'deletionTimestamp': '2026-10-25T20:00:00Z',
                            'ownerReferences': [{'kind': 'Job', 'name': 'volsync-src-data'}]},
               'status': {'phase': 'Running'}}
        self.assertEqual(drill.backup_movers([pod]), [])


if __name__ == '__main__':
    unittest.main()
