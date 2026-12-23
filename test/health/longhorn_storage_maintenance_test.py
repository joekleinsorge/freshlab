"""Cover the weekly trim and orphan-ticket behavior approved for Freshlab."""

import contextlib
from datetime import datetime, timezone
import http.server
import io
import json
from pathlib import Path
import runpy
import tempfile
import threading
import unittest
from unittest import mock
from urllib.error import HTTPError

ROOT = Path(__file__).resolve().parents[2]
MAINTENANCE = runpy.run_path(str(ROOT / 'system/longhorn/files/storage-maintenance.py'))
# Narrow excerpts of the December 21 Longhorn API: a mounted claim and a snapshot-only claim.
FIXTURE = json.loads((Path(__file__).parent / 'fixtures/longhorn-storage-maintenance.json').read_text())
NOW = datetime(2026, 12, 21, 18, 35, tzinfo=timezone.utc)
ORPHAN = 'snapshot-controller-239b863e-fbf9-47b3-81b2-8682046725d2'
SNAPSHOTS = '/apis/longhorn.io/v1beta2/namespaces/longhorn-system/snapshots'


def status(code, message, retry_after=None):
    """A response shaped like the Kubernetes API's, with its Status body."""
    headers = {'Retry-After': str(retry_after)} if retry_after is not None else {}
    return code, headers, {'kind': 'Status', 'apiVersion': 'v1', 'status': 'Failure',
                           'message': message, 'code': code}


CACHE_FILLING = status(429, 'storage is (re)initializing', 1)


class FakeKubernetesAPI:
    """Answer each request with the next scripted response and record what arrived."""

    def __init__(self, responses):
        self.responses = list(responses)
        self.received = []
        api = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def answer(self):
                length = int(self.headers.get('Content-Length') or 0)
                api.received.append((self.command, self.path, self.rfile.read(length),
                                     self.headers.get('Authorization')))
                code, headers, body = api.responses.pop(0)
                data = json.dumps(body).encode()
                self.send_response(code)
                for name, value in {'Content-Type': 'application/json', **headers}.items():
                    self.send_header(name, value)
                self.send_header('Content-Length', str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            do_GET = do_PATCH = answer

        self.server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def client(self, test):
        account = tempfile.TemporaryDirectory()
        test.addCleanup(account.cleanup)
        (Path(account.name) / 'token').write_text('service-account-token\n')
        globals_ = MAINTENANCE['Kubernetes'].request.__globals__
        test.enterContext(mock.patch.dict(globals_, {'ACCOUNT': Path(account.name)}))
        test.addCleanup(self.server.server_close)
        test.addCleanup(self.server.shutdown)
        client = object.__new__(MAINTENANCE['Kubernetes'])
        client.base = f'http://127.0.0.1:{self.server.server_port}'
        client.namespace = 'longhorn-system'
        client.tls = None
        return client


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



class KubernetesRequestRetryTest(unittest.TestCase):
    def call(self, responses, method, *args):
        api = FakeKubernetesAPI(responses)
        client = api.client(self)
        output = io.StringIO()
        with mock.patch('time.sleep') as sleep, contextlib.redirect_stdout(output):
            try:
                result = getattr(client, method)(*args)
            except HTTPError as error:
                error.close()
                result = error
        return result, api.received, [call.args[0] for call in sleep.call_args_list], output.getvalue()

    def test_list_waits_out_429s_while_the_api_server_fills_its_cache(self):
        items = [{'metadata': {'name': 'snapshot-a'}}]
        result, received, sleeps, output = self.call(
            [CACHE_FILLING, CACHE_FILLING, (200, {}, {'items': items})], 'list', 'snapshots')
        self.assertEqual(result, items)
        self.assertEqual([(method, path) for method, path, _, _ in received], [('GET', SNAPSHOTS)] * 3)
        self.assertEqual({auth for _, _, _, auth in received}, {'Bearer service-account-token'})
        self.assertEqual(sleeps, [1, 2])
        self.assertIn(f'Retrying GET {SNAPSHOTS} in 1s (1 of 5): storage is (re)initializing',
                      output)

    def test_patch_is_resent_unchanged_after_a_429(self):
        patch = [{'op': 'test', 'path': '/metadata/resourceVersion', 'value': '7'}]
        path = '/apis/longhorn.io/v1beta2/namespaces/longhorn-system/volumeattachments/pvc-a'
        result, received, sleeps, _ = self.call(
            [status(429, 'Too many requests, please try again later.', 1), (200, {}, {'kind': 'VolumeAttachment'})],
            'request', path, patch)
        self.assertEqual(result, {'kind': 'VolumeAttachment'})
        self.assertEqual([(method, body) for method, _, body, _ in received],
                         [('PATCH', json.dumps(patch).encode())] * 2)
        self.assertEqual(sleeps, [1])

    def test_a_longer_retry_after_wins_up_to_thirty_seconds(self):
        _, _, sleeps, _ = self.call(
            [status(429, 'busy', 9), status(429, 'busy', 120), (200, {}, {'items': []})], 'list', 'snapshots')
        self.assertEqual(sleeps, [9, 30])

    def test_gives_up_with_the_429_after_five_retries(self):
        result, received, sleeps, _ = self.call([CACHE_FILLING] * 6, 'list', 'snapshots')
        self.assertIsInstance(result, HTTPError)
        self.assertEqual(result.code, 429)
        self.assertEqual(len(received), 6)
        self.assertEqual(sleeps, [1, 2, 4, 8, 16])

    def test_other_errors_are_not_retried(self):
        result, received, sleeps, _ = self.call([status(500, 'etcdserver: request timed out')], 'list', 'engines')
        self.assertEqual((result.code, len(received), sleeps), (500, 1, []))
        name = ORPHAN.removeprefix('snapshot-controller-')
        not_found = (404, {}, {'kind': 'Status', 'code': 404, 'details': {'name': name, 'kind': 'snapshots'}})
        result, received, sleeps, _ = self.call([not_found], 'missing_snapshot', name)
        self.assertEqual((result, len(received), sleeps), (True, 1, []))


if __name__ == '__main__':
    unittest.main()
