#!/usr/bin/env python3
"""Require a recent successful run for every declared application restore drill."""
import datetime as dt
import json
from pathlib import Path
import subprocess


def assess(crons, workflows, now, expected_names=None):
    failures = []
    names = {c['metadata']['name'] for c in crons
             if c.get('metadata', {}).get('labels', {}).get('freshlab.kleinsorge.dev/restore-drill') == 'true'}
    if not names:
        return ['No application restore drills are declared']
    expected = set(expected_names) if expected_names is not None else names
    for name in sorted(expected - names):
        failures.append(f'{name}: required CronWorkflow is missing')
    names &= expected
    for name in sorted(names):
        runs = [w for w in workflows if w.get('metadata', {}).get('labels', {}).get('workflows.argoproj.io/cron-workflow') == name]
        if not runs:
            failures.append(f'{name}: has never run')
            continue
        latest = max(runs, key=lambda w: w['metadata']['creationTimestamp'])
        if latest.get('status', {}).get('phase') != 'Succeeded':
            failures.append(f'{name}: latest run did not succeed')
            continue
        try:
            finished = dt.datetime.fromisoformat(latest['status']['finishedAt'].replace('Z', '+00:00'))
            age = (now - finished).total_seconds()
            if age < -300 or age > 35 * 86400:
                raise ValueError('stale or future-dated')
        except (ValueError, KeyError, TypeError):
            failures.append(f'{name}: invalid or stale success timestamp')
    return failures


def main():
    def get(resource):
        return json.loads(subprocess.check_output(['kubectl', '--request-timeout=30s', '-n', 'argocd',
                                                  'get', resource, '-o', 'json']))['items']
    policy = Path(__file__).resolve().parents[1] / 'docs/operations/reliability-policy.json'
    expected = json.loads(policy.read_text())['restore_drills']
    failures = assess(get('cronworkflows'), get('workflows'), dt.datetime.now(dt.timezone.utc), expected)
    if failures:
        raise SystemExit('\n'.join(failures))
    print('Every declared application restore drill passed within 35 days.')


if __name__ == '__main__':
    main()
