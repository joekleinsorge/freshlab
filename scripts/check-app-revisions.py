#!/usr/bin/env python3
"""Wait for Freshlab applications to reconcile the exact tested main revision."""
import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import time

REPOSITORY = 'https://github.com/joekleinsorge/freshlab'


def assess(applications, revision):
    failures, matched = [], 0
    for app in applications:
        spec, status = app['spec'], app.get('status', {})
        sources = spec.get('sources') or [spec.get('source', {})]
        indexes = [i for i, source in enumerate(sources)
                   if source.get('repoURL', '').removesuffix('.git').rstrip('/') == REPOSITORY
                   and source.get('targetRevision', 'HEAD') in ('main', 'HEAD', 'refs/heads/main')]
        if not indexes:
            continue
        matched += 1
        name = app['metadata']['name']
        sync = status.get('sync', {})
        revisions = sync.get('revisions', []) if spec.get('sources') else [sync.get('revision')]
        if any(i >= len(revisions) or revisions[i] != revision for i in indexes):
            failures.append(f'{name}: has not reconciled {revision}')
        if sync.get('status') != 'Synced' or status.get('health', {}).get('status') != 'Healthy':
            failures.append(f'{name}: is not Synced and Healthy')
        if status.get('operationState', {}).get('phase') in ('Running', 'Failed', 'Error'):
            failures.append(f'{name}: sync operation is {status["operationState"]["phase"]}')
    if not matched:
        failures.append('No Freshlab main-branch applications found')
    return failures


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('revision')
    parser.add_argument('--timeout', type=int, default=900)
    args = parser.parse_args()
    if not re.fullmatch(r'[0-9a-f]{40}', args.revision) or args.timeout < 0:
        parser.error('Provide a full commit SHA and nonnegative timeout')
    os.environ.setdefault('KUBECONFIG', str(Path(__file__).resolve().parents[1] / 'metal/kubeconfig.yaml'))
    deadline = time.monotonic() + args.timeout
    while True:
        result = subprocess.run(['kubectl', '--request-timeout=30s', '-n', 'argocd', 'get',
                                 'applications.argoproj.io', '-o', 'json'],
                                capture_output=True, text=True, timeout=40, check=True)
        failures = assess(json.loads(result.stdout)['items'], args.revision)
        if not failures:
            print(f'Freshlab applications reconciled {args.revision}')
            return
        print('\n'.join(failures), flush=True)
        if time.monotonic() >= deadline:
            raise SystemExit('Timed out waiting for the tested Git revision')
        time.sleep(min(15, max(0, deadline - time.monotonic())))


if __name__ == '__main__':
    main()
