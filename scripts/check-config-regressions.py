#!/usr/bin/env python3
"""Reject new Trivy configuration findings and findings in changed source files.

Findings in a vendored Helm chart or in a single manifest can be accepted only
through a reviewed exceptions file (--exceptions). Each exception names the chart
archive or manifest and its SHA-256, so an upgrade or any edit invalidates it and
the findings need review again.
"""
import argparse
from collections import Counter
import hashlib
import json
from pathlib import Path
import tarfile


def source_digest(root, source):
    if not source.is_relative_to(root):
        raise ValueError(f'Finding target escapes the checkout: {source}')
    if source.is_file():
        return hashlib.sha256(source.read_bytes()).hexdigest()
    # Trivy expands vendored Helm archives into virtual template paths. Hash the
    # owning archive without extracting it; any dependency change invalidates it.
    for parent in source.parents:
        if not parent.is_relative_to(root):
            break
        if parent.name != 'charts' or not parent.is_dir():
            continue
        chart_name = source.relative_to(parent).parts[0]
        candidates = []
        for path in parent.glob('*.tgz'):
            with tarfile.open(path, 'r:gz') as archive:
                first = archive.next()
                if first and first.name.split('/')[0] == chart_name:
                    candidates.append(path)
        if len(candidates) == 1:
            return hashlib.sha256(candidates[0].read_bytes()).hexdigest()
    raise ValueError(f'Finding target has no verifiable source file or vendored chart: {source}')


def findings(report, root):
    if report.get('SchemaVersion') != 2 or not isinstance(report.get('Results'), list):
        raise ValueError('Expected a complete Trivy JSON report with schema version 2')
    root = root.resolve()
    result = Counter()
    for item in report['Results']:
        problems = [m for m in item.get('Misconfigurations', [])
                    if m.get('Status') == 'FAIL' and m.get('Severity') in ('HIGH', 'CRITICAL')]
        if not problems:
            continue
        target = Path(item['Target'])
        source = (root / target).resolve()
        digest = source_digest(root, source)
        for problem in problems:
            result[(source.relative_to(root).as_posix(), problem['ID'], problem['Message'], digest)] += 1
    return result


def assess(previous, current, previous_root, current_root):
    before = findings(previous, previous_root)
    after = findings(current, current_root)
    return after - before, after & before


def load_exceptions(document, root):
    """Return the accepted counts per (target, rule, archive digest), and warnings."""
    entries = document.get('exceptions')
    if not isinstance(entries, list):
        raise ValueError('Exceptions file needs an "exceptions" list')
    root = root.resolve()
    allowed, warnings = Counter(), []
    for entry in entries:
        if ('archive' in entry) == ('manifest' in entry):
            raise ValueError(f'Exception must name exactly one archive or manifest: {entry}')
        manifest = 'manifest' in entry
        name = entry['manifest'] if manifest else entry['archive']
        source = (root / name).resolve()
        suffixes = ('.yaml', '.yml') if manifest else ('.tgz',)
        if not source.is_relative_to(root) or source.suffix not in suffixes:
            raise ValueError(f'Exception must name a vendored chart archive or a manifest: {name}')
        reasons = entry['reasons']
        if not entry.get('reviewed') or not isinstance(reasons, dict):
            raise ValueError(f'Exception for {name} needs a review date and reasons')
        if not source.is_file():
            warnings.append(f'{name} no longer exists; remove its exception')
            continue
        digest = hashlib.sha256(source.read_bytes()).hexdigest()
        if digest != entry['sha256']:
            warnings.append(f'{name} changed since its exception was reviewed; '
                            'its findings are no longer accepted')
            continue
        for finding in entry['findings']:
            target = (root / finding['target']).resolve()
            inside = target == source if manifest else target.is_relative_to(source.parent)
            if not inside or not str(reasons.get(finding['id'], '')).strip():
                raise ValueError(f'Exception finding must sit in {name} and have a reason: {finding}')
            if not isinstance(finding['count'], int) or finding['count'] < 1:
                raise ValueError(f'Exception count must be a positive integer: {finding}')
            allowed[(target.relative_to(root).as_posix(), finding['id'], digest)] += finding['count']
    return allowed, warnings


def apply_exceptions(regressions, allowed):
    """Split regressions into those still failing and those an exception accepts."""
    budget, failing, accepted = Counter(allowed), Counter(), Counter()
    for key in sorted(regressions):
        target, ident, _, digest = key
        take = min(regressions[key], budget[(target, ident, digest)])
        budget[(target, ident, digest)] -= take
        if take:
            accepted[key] = take
        if regressions[key] > take:
            failing[key] = regressions[key] - take
    return failing, accepted


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('baseline', type=Path)
    parser.add_argument('current', type=Path)
    parser.add_argument('--base-root', type=Path, required=True)
    parser.add_argument('--head-root', type=Path, required=True)
    parser.add_argument('--exceptions', type=Path,
                        help='reviewed exceptions for vendored chart and manifest findings (read from the head checkout)')
    args = parser.parse_args()
    try:
        regressions, existing = assess(json.loads(args.baseline.read_text()),
                                      json.loads(args.current.read_text()), args.base_root, args.head_root)
        allowed, warnings = Counter(), []
        if args.exceptions:
            allowed, warnings = load_exceptions(json.loads(args.exceptions.read_text()), args.head_root)
        regressions, accepted = apply_exceptions(regressions, allowed)
    except (OSError, ValueError, KeyError, TypeError) as error:
        raise SystemExit(f'Configuration scan could not be verified: {error}') from error
    for warning in warnings:
        print(f'Warning: {warning}')
    print(f'Existing findings in byte-identical files: {sum(existing.values())}')
    print(f'New findings accepted by reviewed exceptions: {sum(accepted.values())}')
    print(f'New findings or findings in changed files: {sum(regressions.values())}')
    for (target, ident, message, _), count in sorted(regressions.items()):
        print(f'{target}: {ident}: {message} (count={count})')
    if regressions:
        raise SystemExit(1)


if __name__ == '__main__':
    main()
