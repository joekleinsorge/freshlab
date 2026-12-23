"""Guard Longhorn filesystem trim and remove orphan snapshot attachment tickets."""

import argparse
import json
import os
import re
import ssl
import time
from collections import defaultdict
from datetime import datetime, timedelta, timezone
from pathlib import Path
from urllib.error import HTTPError
from urllib.parse import quote
from urllib.request import Request, urlopen

ACCOUNT = Path('/var/run/secrets/kubernetes.io/serviceaccount')
MANAGER = 'http://longhorn-backend:9500/v1/volumes'
TICKET_PREFIX = 'snapshot-controller-'
SNAPSHOT_NAME = re.compile(r'(?:snapshot-)?[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}')
ENGINE_IMAGE = re.compile(r'(?:docker.io/)?longhornio/longhorn-engine:v(\d+)\.(\d+)\.(\d+)')
MIN_ENGINE = (1, 13, 1)
TRIM_LABELS = ('recurring-job-group.longhorn.io/default',
               'recurring-job.longhorn.io/freshlab-filesystem-trim')
# Seconds to wait before each retry of a request the API server answered with 429.
# An API server builds its cache of a resource on the first request for it after
# starting, and answers 429 until the cache is full; that failed a cleanup run on
# 2026-12-22. Flow control also answers 429 under load. The 31 s total fits inside
# the cleanup Job's 600 s deadline, and a longer Retry-After from the server wins.
RETRY_DELAYS = (1, 2, 4, 8, 16)
MAX_RETRY_AFTER = 30


class Kubernetes:
    def __init__(self, namespace):
        self.base = 'https://kubernetes.default.svc'
        self.namespace = quote(namespace, safe='')
        self.tls = ssl.create_default_context(cafile=str(ACCOUNT / 'ca.crt'))

    def request(self, path, patch=None):
        for attempt, delay in enumerate(RETRY_DELAYS + (None,), 1):
            request = Request(self.base + path)
            request.add_header('Authorization', 'Bearer ' + (ACCOUNT / 'token').read_text().strip())
            request.add_header('Accept', 'application/json')
            if patch is not None:
                request.method = 'PATCH'
                request.data = json.dumps(patch).encode()
                request.add_header('Content-Type', 'application/json-patch+json')
            try:
                with urlopen(request, timeout=20, context=self.tls) as response:
                    return json.load(response)
            except HTTPError as error:
                # A 429 means the API server did not run the request, so a patch is safe
                # to resend; its resourceVersion test still rejects a stale one.
                if error.code != 429 or delay is None:
                    raise
                delay = max(delay, retry_after(error))
                print(f'Retrying {request.get_method()} {path} in {delay}s '
                      f'({attempt} of {len(RETRY_DELAYS)}): {status_message(error)}')
                error.close()
                time.sleep(delay)

    def path(self, resource, name=''):
        return f'/apis/longhorn.io/v1beta2/namespaces/{self.namespace}/{resource}' + (
            '/' + quote(name, safe='') if name else '')

    def list(self, resource):
        return self.request(self.path(resource))['items']

    def missing_snapshot(self, name):
        try:
            self.request(self.path('snapshots', name))
        except HTTPError as error:
            if error.code == 404:
                details = json.load(error).get('details') or {}
                if details.get('name') == name and details.get('kind') == 'snapshots':
                    return True
            raise
        return False

    def pv(self, name):
        return self.request('/api/v1/persistentvolumes/' + quote(name, safe=''))


def retry_after(error):
    try:
        return min(int(error.headers.get('Retry-After', 0)), MAX_RETRY_AFTER)
    except ValueError:
        return 0


def status_message(error):
    try:
        return json.load(error).get('message') or f'HTTP {error.code}'
    except (AttributeError, OSError, ValueError):
        return f'HTTP {error.code}'


def by_name(items):
    return {item['metadata']['name']: item for item in items}


def engines_by_volume(items):
    volumes = defaultdict(list)
    for item in items:
        volumes[item['spec']['volumeName']].append(item)
    return volumes


def stable_engine(engines):
    if len(engines) != 1:
        return None
    engine = engines[0]
    status = engine['status']
    modes = status.get('replicaModeMap') or {}
    if (engine['metadata'].get('deletionTimestamp') or status.get('currentState') != 'running'
            or not modes or any(mode != 'RW' for mode in modes.values())
            or status.get('isExpanding')
            or any(p.get('isPurging') for p in (status.get('purgeStatus') or {}).values())
            or any(b.get('state') not in ('complete', 'error')
                   for b in (status.get('backupStatus') or {}).values())
            or any(r.get('isRebuilding') for r in (status.get('rebuildStatus') or {}).values())):
        return None
    return engine


def trim_candidate(volume, attachment):
    status = volume['status']
    claim = status.get('kubernetesStatus') or {}
    labels = volume['metadata'].get('labels') or {}
    tickets = attachment.get('spec', {}).get('attachmentTickets') or {}
    ticket_status = attachment.get('status', {}).get('attachmentTicketStatuses') or {}
    return (not volume['metadata'].get('deletionTimestamp')
            and any(labels.get(key) == 'enabled' for key in TRIM_LABELS)
            and volume['spec'].get('dataEngine') == 'v1'
            and status.get('state') == 'attached' and status.get('robustness') == 'healthy'
            and not status.get('restoreRequired') and not status.get('frontendDisabled')
            and claim.get('pvStatus') == 'Bound' and claim.get('pvName')
            and not claim.get('lastPVCRefAt') and not claim.get('lastPodRefAt')
            and any(p.get('podStatus') == 'Running' for p in claim.get('workloadsStatus') or [])
            and any(ticket.get('type') == 'csi-attacher'
                    and ticket_status.get(key, {}).get('satisfied') is True
                    for key, ticket in tickets.items()))


def patched_engine(volume, engine):
    running = engine['status'].get('currentImage')
    match = ENGINE_IMAGE.fullmatch(running or '')
    return (match is not None and tuple(map(int, match.groups())) >= MIN_ENGINE
            and running == engine['spec'].get('image') == volume['status'].get('currentImage')
            and running == volume['spec'].get('image'))


def trim_filesystem(name):
    request = Request(f'{MANAGER}/{quote(name, safe="")}?action=trimFilesystem', data=b'{}',
                      headers={'Content-Type': 'application/json'}, method='POST')
    try:
        with urlopen(request, timeout=3605):  # The manager allows up to an hour for fstrim.
            return True
    except HTTPError as error:
        if error.code == 500:
            message = json.load(error).get('message', '')
            if message == f'unable to trim filesystem for volume {name}: failed to find valid mountpoint':
                return False
        raise


def run_trim(api, apply):
    attachments = by_name(api.list('volumeattachments'))
    engines = engines_by_volume(api.list('engines'))
    trimmed = blocked = failed = 0
    for volume in api.list('volumes'):
        name = volume['metadata']['name']
        if not trim_candidate(volume, attachments.get(name, {})):
            continue
        engine = stable_engine(engines[name])
        if engine is None:
            print(f'Deferred {name}: engine is not stable')
            continue
        try:
            pv = api.pv(volume['status']['kubernetesStatus']['pvName'])['spec']
            csi = pv.get('csi') or {}
            if (csi.get('driver') != 'driver.longhorn.io' or csi.get('volumeHandle') != name
                    or pv.get('volumeMode', 'Filesystem') != 'Filesystem'):
                continue
            if not patched_engine(volume, engine):
                print(f'Blocked {name}: requires a running Longhorn engine at v1.13.1 or later')
                blocked += 1
                continue
            if engine['status'].get('unmapMarkSnapChainRemovedEnabled') is not False:
                print(f'Blocked {name}: snapshot removal during trim is enabled or unknown')
                blocked += 1
                continue
            if not apply:
                print(f'Would trim {name}')
            elif trim_filesystem(name):
                print(f'Trimmed {name}')
                trimmed += 1
            else:
                print(f'Skipped {name}: no longer mounted')
        except (OSError, ValueError) as error:
            print(f'Trim failed for {name}: {error}')
            failed += 1
    print(f'Trim summary: {trimmed} trimmed, {blocked} blocked by safety checks, {failed} failed')
    return blocked + failed > 0


def orphan_patch(attachment, engine, known_snapshots, now):
    if engine is None or engine['status'].get('snapshots') is None:
        return []
    checks = []
    removals = []
    tickets = attachment.get('spec', {}).get('attachmentTickets') or {}
    statuses = attachment.get('status', {}).get('attachmentTicketStatuses') or {}
    for key, ticket in sorted(tickets.items()):
        name = key.removeprefix(TICKET_PREFIX)
        if (not key.startswith(TICKET_PREFIX) or ticket.get('id') != key
                or ticket.get('type') != 'snapshot-controller' or not SNAPSHOT_NAME.fullmatch(name)
                or name in known_snapshots or name in engine['status']['snapshots']):
            continue
        transition = next((c.get('lastTransitionTime') for c in statuses.get(key, {}).get('conditions', [])
                           if c.get('type') == 'Satisfied'), None)
        if not transition or datetime.fromisoformat(transition) > now - timedelta(hours=6):
            continue
        path = '/spec/attachmentTickets/' + key
        checks.append({'op': 'test', 'path': path, 'value': ticket})
        removals.append({'op': 'remove', 'path': path})
    if not removals:
        return []
    # Test the exact attachment version before touching the map: new tickets or a controller update win.
    return [{'op': 'test', 'path': '/metadata/resourceVersion',
             'value': attachment['metadata']['resourceVersion']}] + checks + removals


def run_cleanup(api, apply):
    snapshots = by_name(api.list('snapshots'))
    engines = engines_by_volume(api.list('engines'))
    now = datetime.now(timezone.utc)
    count = failed = 0
    for attachment in api.list('volumeattachments'):
        name = attachment['metadata']['name']
        if attachment['metadata'].get('deletionTimestamp') or attachment['spec'].get('volume') != name:
            continue
        patch = orphan_patch(attachment, stable_engine(engines[name]), snapshots, now)
        if not patch:
            continue
        ids = [op['path'].split('/')[-1] for op in patch if op['op'] == 'remove']
        try:
            if not all(api.missing_snapshot(ticket.removeprefix(TICKET_PREFIX)) for ticket in ids):
                print(f'Deferred {name}: a candidate snapshot exists now')
                continue
            if apply:
                engine_name = engines[name][0]['metadata']['name']
                current_engine = stable_engine([api.request(api.path('engines', engine_name))])
                current = orphan_patch(attachment, current_engine, snapshots, now)
                if current != patch:
                    print(f'Deferred {name}: the engine or its snapshot inventory changed')
                    continue
                api.request(api.path('volumeattachments', name), patch)
            print(f'{"Removed" if apply else "Would remove"} {name}: {", ".join(ids)}')
            count += len(ids)
        except (OSError, ValueError) as error:
            print(f'Cleanup failed for {name}: {error}')
            failed += 1
    print(f'Cleanup summary: {count} orphan tickets {"removed" if apply else "eligible"}, {failed} failed')
    return failed > 0


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action', choices=['trim', 'cleanup'])
    parser.add_argument('--apply', action='store_true', help='make changes; otherwise report only')
    args = parser.parse_args()
    api = Kubernetes(os.environ['POD_NAMESPACE'])
    return (run_trim if args.action == 'trim' else run_cleanup)(api, args.apply)


if __name__ == '__main__':
    raise SystemExit(main())
