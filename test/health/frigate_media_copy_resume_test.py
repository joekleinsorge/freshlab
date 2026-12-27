"""A restarted Frigate copy must keep its stop count and wait a quiet interval.

The suspended Job and its first-stop checkpoint come from the live copy on
December 27, 2026. Its recovery rule is in docs/longhorn-rebuild-recovery.md.
"""
import importlib.util
import json
from pathlib import Path
from types import SimpleNamespace
import unittest
from unittest.mock import call, patch

path = Path(__file__).resolve().parents[2] / 'scripts/copy-frigate-media.py'
spec = importlib.util.spec_from_file_location('copy_frigate_media', path)
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)

SOURCE = 'frigate-media-interim-replicated'
TARGET = 'frigate-media-replicated'
JOB = 'frigate-media-copy'
FIRST_STOP = {'rate': 10000, 'stops': 1, 'reduce': False, 'quiet_nodes': ['metal3']}


def restarted_watcher(saved):
    job = {
        'metadata': {'annotations': {module.CHECKPOINT: json.dumps(saved)}},
        'spec': {'suspend': True, 'template': {'spec': {'volumes': [
            {'name': 'source', 'persistentVolumeClaim': {'claimName': SOURCE, 'readOnly': True}},
            {'name': 'target', 'persistentVolumeClaim': {'claimName': TARGET}},
        ]}}},
    }
    args = SimpleNamespace(source=SOURCE, target=TARGET, recover_stops=None, log=None, hours=8)
    nodes = {'items': [{'metadata': {'name': n}, 'status': {'addresses': [
        {'type': 'Hostname', 'address': n}]}} for n in ('metal1', 'metal2', 'metal3')]}
    with (patch.object(module, 'kjson', return_value=nodes),
          patch.object(module.Watch, 'volume'),
          patch.object(module.Watch, 'replica_nodes', side_effect=[{'metal2'}, {'metal2', 'metal3'}])):
        return module.Watch(args, module.existing_checkpoint(job, args), started=1798337612)


class FrigateCopyResumeTest(unittest.TestCase):
    def test_restart_waits_ten_minutes_even_after_twenty_readings(self):
        watcher = restarted_watcher(FIRST_STOP)
        with patch.object(module, 'set_suspend') as suspend, patch.object(module, 'apply_configmap'):
            for reading in range(0, 600, 30):
                watcher.resume_if_quiet(reading)
            suspend.assert_not_called()
            watcher.resume_if_quiet(600)
            suspend.assert_called_once_with(JOB, False, FIRST_STOP)

    def test_next_health_stop_increments_kept_count_and_halves_rate_once(self):
        watcher = restarted_watcher(FIRST_STOP)
        second_stop = {'rate': 10000, 'stops': 2, 'reduce': True, 'quiet_nodes': ['metal3']}
        reduced = {'rate': 5000, 'stops': 2, 'reduce': False, 'quiet_nodes': ['metal3']}
        with (patch.object(module, 'set_suspend') as suspend,
              patch.object(module, 'apply_configmap') as configure):
            for reading in range(0, 601, 30):
                watcher.resume_if_quiet(reading)
            watcher.suspend_for_health('metal2 slow WAL fsyncs 5 or more for three readings')
            suspend.assert_called_with(JOB, True, second_stop)
            watcher = restarted_watcher(suspend.call_args.args[2])
            for reading in range(0, 601, 30):
                watcher.resume_if_quiet(reading)
            self.assertEqual(configure.call_args_list, [call(10000), call(5000)])
            suspend.assert_called_with(JOB, False, reduced)
            watcher = restarted_watcher(suspend.call_args.args[2])
            for reading in range(0, 601, 30):
                watcher.resume_if_quiet(reading)
            self.assertEqual(configure.call_args_list, [call(10000), call(5000), call(5000)])
            suspend.assert_called_with(JOB, False, reduced)


if __name__ == '__main__':
    unittest.main()
