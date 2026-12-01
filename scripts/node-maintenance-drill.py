#!/usr/bin/env python3
"""Rehearse one-node evacuation and recovery; default to read-only preflight."""
import argparse
import datetime as dt
import json
import os
from pathlib import Path
import subprocess
import time

ROOT = Path(__file__).resolve().parents[1]


def kubectl(*args):
    return subprocess.check_output(['kubectl', '--request-timeout=30s', *args], text=True)


def preflight(nodes, target):
    by_name = {n['metadata']['name']: n for n in nodes}
    if target not in by_name:
        raise ValueError('Unknown node')
    for node in nodes:
        conditions = {c['type']: c['status'] for c in node.get('status', {}).get('conditions', [])}
        if conditions.get('Ready') != 'True' or any(conditions.get(p) != 'False' for p in ('DiskPressure', 'MemoryPressure', 'PIDPressure')):
            raise ValueError('Every node must be Ready without pressure before a drill')
        if node.get('spec', {}).get('unschedulable'):
            raise ValueError('Finish existing node maintenance before starting a drill')
    remaining_masters = [n for n in nodes if n['metadata']['name'] != target
                         and 'node-role.kubernetes.io/control-plane' in n['metadata'].get('labels', {})]
    if len(remaining_masters) < 2:
        raise ValueError('The drill must leave at least two healthy control-plane nodes')


def backup_movers(pods):
    return [p for p in pods if p.get('status', {}).get('phase') == 'Running'
            and not p['metadata'].get('deletionTimestamp')
            and any(o.get('kind') == 'Job' and o.get('name', '').startswith('volsync-src-')
                    for o in p['metadata'].get('ownerReferences', []))]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('node')
    parser.add_argument('--execute', action='store_true', help='Cordon and drain this one node, respecting PDBs')
    parser.add_argument('--require-backup-load', action='store_true', help='Require running backup movers before and after evacuation')
    args = parser.parse_args()
    os.environ.setdefault('KUBECONFIG', str(ROOT / 'metal/kubeconfig.yaml'))
    preflight(json.loads(kubectl('get', 'nodes', '-o', 'json'))['items'], args.node)
    subprocess.run([str(ROOT / 'scripts/cluster-smoke-test')], check=True, timeout=1200)
    subprocess.run(['python3', str(ROOT / 'scripts/check-failure-capacity.py'), '--exclude-node', args.node], check=True)
    def active_backups():
        return backup_movers(json.loads(kubectl('get', 'pods', '-A', '-o', 'json'))['items'])
    movers = active_backups()
    print(f'Active backup movers before drill: {len(movers)}', flush=True)
    if args.require_backup_load and not movers:
        raise SystemExit('No running backup movers; retry during a declared backup window')
    if not args.execute:
        print('Preflight passed. --execute performs a controlled drain; no node is powered off.')
        return
    started = dt.datetime.now(dt.timezone.utc)
    began = time.monotonic()
    # Do not evict Longhorn replicas: this rehearses workload scheduling and
    # RWO reattachment. Disk migration uses rolling-node-maintenance.sh instead.
    try:
        kubectl('cordon', args.node)
        kubectl('drain', args.node, '--ignore-daemonsets', '--delete-emptydir-data',
                '--grace-period=60', '--timeout=15m')
        deadline = time.monotonic() + 900
        while True:
            result = subprocess.run([str(ROOT / 'scripts/cluster-smoke-test')],
                                    timeout=max(1, int(deadline - time.monotonic())))
            if result.returncode == 0:
                break
            if time.monotonic() >= deadline:
                raise SystemExit('Workloads did not recover within the drill deadline')
            time.sleep(15)
        after = active_backups()
        if args.require_backup_load and not after:
            raise SystemExit('Backup load ended before verification; concurrency was not demonstrated')
        print(json.dumps({'node': args.node, 'started': started.isoformat(),
                          'recovery_seconds': round(time.monotonic() - began),
                          'backup_movers_before': len(movers), 'backup_movers_after': len(after),
                          'result': 'drain-rehearsal-passed'}))
    finally:
        kubectl('uncordon', args.node)
    subprocess.run([str(ROOT / 'scripts/cluster-smoke-test')], check=True, timeout=1200)


if __name__ == '__main__':
    main()
