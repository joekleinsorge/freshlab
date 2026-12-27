#!/usr/bin/env python3
"""Require the latest completed main-branch smoke run to be successful and fresh."""
import argparse
import datetime as dt
import json
from pathlib import Path


def assess(runs, now, max_age_seconds=7200):
    completed = [r for r in runs if r.get('status') == 'completed'
                 and r.get('head_branch') == 'main'
                 and r.get('event') in ('schedule', 'workflow_dispatch', 'workflow_run')
                 and r.get('conclusion') != 'skipped']
    if not completed:
        raise ValueError('No non-skipped completed trusted main-branch smoke check exists')
    latest = max(completed, key=lambda r: r['run_started_at'])
    if latest.get('conclusion') != 'success':
        raise ValueError(f"Latest smoke check {latest['id']} concluded {latest.get('conclusion')}")
    started = dt.datetime.fromisoformat(latest['run_started_at'].replace('Z', '+00:00'))
    age = (now - started).total_seconds()
    if age < -300 or age > max_age_seconds:
        raise ValueError(f'Latest smoke check is stale or future-dated ({age:.0f}s)')
    return latest


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('runs', type=Path)
    args = parser.parse_args()
    try:
        latest = assess(json.loads(args.runs.read_text())['workflow_runs'], dt.datetime.now(dt.timezone.utc))
    except (ValueError, KeyError, TypeError) as error:
        raise SystemExit(str(error)) from error
    print(f"Latest completed smoke check passed: {latest['id']} ({latest['run_started_at']})")


if __name__ == '__main__':
    main()
