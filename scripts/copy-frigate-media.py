#!/usr/bin/env python3
"""Copy Frigate's media from a retired claim into the claim Frigate records to.

Frigate's recordings volume cannot grow or gain a copy in place without
stalling a P300 voter: Longhorn 1.13.1 cannot slow a V1 rebuild, and the
snapshot cleanup after an expansion rewrites the whole volume head on every
copy (NODE-008). Frigate therefore moves to a new, empty claim, and this script
copies the old claim's media in with a throttled rsync Job.

  inventory  list the source claim against Frigate's database; writes nothing
  copy       run the copy Job under the stop rule below
  check      compare the target with the source and with Frigate's database

The copy never deletes and never overwrites a file on the target, because
Frigate records there meanwhile. It copies clips and exports first, then
recordings newest hour first, so a stopped copy has kept the newest footage.
See docs/longhorn-rebuild-recovery.md#frigates-copies-stay-off-metal1.
"""
import argparse
import collections
import datetime
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time
import urllib.parse

ROOT = Path(__file__).resolve().parents[1]
NAMESPACE = 'frigate'
CONFIGMAP = 'frigate-media-copy'
JOBS = {'list': 'frigate-media-inventory', 'copy': 'frigate-media-copy'}
FRIGATE_SELECTOR = 'app.kubernetes.io/name=frigate,app.kubernetes.io/instance=frigate'
PROMETHEUS = ('/api/v1/namespaces/kube-prometheus-stack/services/'
              'kube-prometheus-stack-prometheus:9090/proxy/api/v1/query')
DEFAULT_RATE_KIB = 10000
MIN_RATE_KIB = 2500

# Runs in the Job. The listing comes first: check compares the target with it,
# and the source is mounted read-only, so it stays true. PID 1 forwards SIGTERM
# to every rsync process so that a suspended Job leaves no partial file behind.
COPY_SH = r'''#!/bin/bash
set -euo pipefail
trap 'kill -TERM -1 2>/dev/null; wait; exit 143' TERM
src=/source/frigate
dst=/target/frigate
log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }
cd "$src"
shopt -s globstar nullglob dotglob
for d in "" **/; do
  files=()
  for f in "$d"*; do [[ -f $f && ! -L $f ]] && files+=("$f"); done
  if ((${#files[@]})); then stat -c $'SRC\t%n\t%s\t%Y' -- "${files[@]}"; fi
done
log "listed $src"
[[ $MODE == list ]] && exit 0
copy() {
  mkdir -p "$dst/$1"
  rsync -a --ignore-existing --stats --bwlimit="$(cat /scripts/bwlimit-kib)" \
    --exclude=/preview_restart_cache/ "$src/$1/" "$dst/$1/" >/tmp/rsync.out &
  wait $!
  log "copied $1 at $(cat /scripts/bwlimit-kib) KiB/s:" \
    "$(grep -E '^(Number of regular files transferred|Total transferred file size)' /tmp/rsync.out | tr '\n' ' ')"
}
for d in clips exports; do
  if [[ -d $d ]]; then copy "$d"; fi
done
# Hour folders are named in UTC. One past the longest review retention is
# expired in Frigate's database whatever its review items were.
cutoff=$(date -u -d "$RETAIN_HOURS hours ago" +%Y-%m-%d/%H)
for day in $(ls -1 recordings | sort -r); do
  for hour in $(ls -1 "recordings/$day" | sort -r); do
    if [[ $day/$hour < $cutoff ]]; then
      log "skipped recordings/$day/$hour: past retention"
      continue
    fi
    copy "recordings/$day/$hour"
  done
done
log done
'''

# Runs in Frigate's container, which holds the database and the target claim.
# mode=ro opens no write transaction, so Frigate's own writes are not blocked.
DB_PY = r'''
import json, sqlite3
db = sqlite3.connect("file:/config/frigate.db?mode=ro", uri=True, timeout=30)
q = lambda sql: [list(r) for r in db.execute(sql)]
print(json.dumps({
    "recordings": q("select path, start_time from recordings"),
    "events": q("select id, camera from event"),
    "review": q("select thumb_path from reviewsegment where thumb_path is not null"),
    "previews": q("select path from previews"),
    "exports": q("select video_path from export") + q("select thumb_path from export"),
}))
'''
TARGET_SH = r'''find /media/frigate -type f -printf 'DST\t%P\t%s\t%T@\n' '''


def kubectl(args, data=None, check=True):
    cmd = ['kubectl', '--request-timeout=60s']
    if ARGS.context:
        cmd += ['--context', ARGS.context]
    result = subprocess.run(cmd + list(args), input=data, capture_output=True, text=True)
    if check and result.returncode:
        raise SystemExit(f'kubectl {" ".join(args[:3])} failed: {result.stderr.strip()}')
    return result.stdout


def kjson(*args):
    return json.loads(kubectl([*args, '-o', 'json']))


def now():
    return datetime.datetime.now(datetime.timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')


def volsync_image():
    """The VolSync mover image already pinned for the cluster; it ships rsync."""
    values = (ROOT / 'system/volsync-system/values.yaml').read_text()
    return re.search(r'image:\s*(quay\.io/backube/volsync@sha256:[0-9a-f]{64})', values).group(1)


def frigate_pod():
    pods = kjson('-n', NAMESPACE, 'get', 'pods', '-l', FRIGATE_SELECTOR)['items']
    running = [p for p in pods if p['status'].get('phase') == 'Running']
    if len(running) != 1:
        raise SystemExit(f'expected one running Frigate pod, found {len(running)}')
    return running[0]


def frigate_exec(command, data=None):
    return kubectl(['-n', NAMESPACE, 'exec', '-i', frigate_pod()['metadata']['name'],
                    '-c', 'frigate', '--', *command], data=data)


def frigate_claim():
    for volume in frigate_pod()['spec']['volumes']:
        if volume.get('name') == 'media':
            return volume['persistentVolumeClaim']['claimName']
    raise SystemExit('Frigate mounts no media claim')


def job_manifest(mode, source, target, retain_days):
    mounts = [{'name': 'source', 'mountPath': '/source', 'readOnly': True},
              {'name': 'scripts', 'mountPath': '/scripts', 'readOnly': True}]
    volumes = [{'name': 'source', 'persistentVolumeClaim': {'claimName': source, 'readOnly': True}},
               {'name': 'scripts', 'configMap': {'name': CONFIGMAP}}]
    if mode == 'copy':
        mounts.append({'name': 'target', 'mountPath': '/target'})
        volumes.append({'name': 'target', 'persistentVolumeClaim': {'claimName': target}})
    labels = {'app.kubernetes.io/name': JOBS[mode]}
    return {
        'apiVersion': 'batch/v1', 'kind': 'Job',
        'metadata': {'name': JOBS[mode], 'namespace': NAMESPACE, 'labels': labels},
        'spec': {
            # A suspend may end a pod in failure; the watcher gives up after
            # five stops, so stops alone never exhaust this.
            'backoffLimit': 6,
            'template': {
                'metadata': {'labels': labels},
                'spec': {
                    'restartPolicy': 'Never',
                    'terminationGracePeriodSeconds': 30,
                    # Both claims are ReadWriteOnce, and the target is attached
                    # on Frigate's node.
                    'affinity': {'podAffinity': {'requiredDuringSchedulingIgnoredDuringExecution': [{
                        'labelSelector': {'matchLabels': {'app.kubernetes.io/name': 'frigate',
                                                          'app.kubernetes.io/instance': 'frigate'}},
                        'topologyKey': 'kubernetes.io/hostname'}]}},
                    'containers': [{
                        'name': 'copy',
                        'image': volsync_image(),
                        'command': ['/bin/bash', '/scripts/copy.sh'],
                        'env': [{'name': 'MODE', 'value': mode},
                                {'name': 'RETAIN_HOURS', 'value': str(retain_days * 24 + 1)}],
                        # Root keeps Frigate's ownership on the copies.
                        'securityContext': {'runAsUser': 0, 'allowPrivilegeEscalation': False},
                        'resources': {'requests': {'cpu': '100m', 'memory': '128Mi'},
                                      'limits': {'cpu': '1', 'memory': '512Mi'}},
                        'volumeMounts': mounts,
                    }],
                    'volumes': volumes,
                },
            },
        },
    }


def apply_configmap(rate_kib):
    manifest = {'apiVersion': 'v1', 'kind': 'ConfigMap',
                'metadata': {'name': CONFIGMAP, 'namespace': NAMESPACE},
                'data': {'copy.sh': COPY_SH, 'bwlimit-kib': str(rate_kib)}}
    kubectl(['apply', '-f', '-'], data=json.dumps(manifest))


def job_state(name):
    job = kjson('-n', NAMESPACE, 'get', 'job', name)
    status = job.get('status', {})
    for condition in status.get('conditions', []):
        if condition['type'] in ('Complete', 'SuccessCriteriaMet') and condition['status'] == 'True':
            return 'succeeded'
        if condition['type'] == 'Failed' and condition['status'] == 'True':
            return 'failed'
    return 'suspended' if job['spec'].get('suspend') else 'running'


def set_suspend(name, value):
    kubectl(['-n', NAMESPACE, 'patch', 'job', name, '--type', 'merge',
             '-p', json.dumps({'spec': {'suspend': value}})])


def job_logs(name):
    """Logs of the Job's last pod that listed the source in full."""
    pods = kjson('-n', NAMESPACE, 'get', 'pods', '-l', f'job-name={name}')['items']
    pods.sort(key=lambda p: p['metadata']['creationTimestamp'], reverse=True)
    for pod in pods:
        logs = kubectl(['-n', NAMESPACE, 'logs', pod['metadata']['name']], check=False)
        if ' listed /source/frigate' in logs:
            return logs
    raise SystemExit(f'no pod of job/{name} has a complete source listing')


def listing(text, prefix):
    files = {}
    for line in text.splitlines():
        parts = line.split('\t')
        if len(parts) == 4 and parts[0] == prefix:
            files[parts[1]] = (int(parts[2]), int(float(parts[3])))
    return files


def database():
    data = json.loads(frigate_exec(['python3', '-'], data=DB_PY))
    rel = lambda p: p[len('/media/frigate/'):] if p and p.startswith('/media/frigate/') else None
    return {
        'recordings': {rel(p): start for p, start in data['recordings'] if rel(p)},
        'event_ids': {i for i, _ in data['events']},
        'paths': {rel(r[0]) for key in ('review', 'previews', 'exports') for r in data[key] if rel(r[0])},
    }


def clip_kind(path):
    """Frigate's own clip files, by name; anything else is never removed."""
    name = path.rsplit('/', 1)[-1]
    if path.startswith(('clips/review/', 'clips/previews/')):
        return 'path'
    if re.fullmatch(r'clips/[^/]+-\d+\.\d+-[a-z0-9]+(-clean)?\.(jpg|png|webp)', path) or \
            re.fullmatch(r'clips/thumbs/[^/]+/\d+\.\d+-[a-z0-9]+\.webp', path):
        return 'event', re.search(r'\d+\.\d+-[a-z0-9]+', name).group(0)
    return None


def wanted(path, db):
    """Whether the target must hold this source file."""
    if path.startswith('recordings/'):
        return path in db['recordings']
    # Frames Frigate saves at shutdown to finish the hour's preview; it already
    # started on the target without them, so they are not copied.
    if path.startswith('clips/preview_restart_cache/'):
        return False
    if path in db['paths']:
        return True
    kind = clip_kind(path)
    if kind is None:
        return True
    return kind != 'path' and kind[1] in db['event_ids']


def removable(path):
    """Files whose only owner is a database row; others are never removed."""
    return path.startswith('recordings/') or clip_kind(path) is not None


def summarize(files):
    sizes = collections.Counter()
    for path, (size, _) in files.items():
        parts = path.split('/')
        key = '/'.join(parts[:2]) if parts[0] == 'recordings' else parts[0]
        sizes[key] += size
    return {k: round(v / 2**30, 2) for k, v in sorted(sizes.items())}


def cmd_inventory(args):
    apply_configmap(args.rate_kib)
    kubectl(['-n', NAMESPACE, 'delete', 'job', JOBS['list'], '--ignore-not-found', '--wait'])
    kubectl(['apply', '-f', '-'],
            data=json.dumps(job_manifest('list', args.source, None, args.retain_days)))
    deadline = time.monotonic() + 1800
    while job_state(JOBS['list']) == 'running':
        if time.monotonic() > deadline:
            raise SystemExit('inventory did not finish in 30 minutes')
        time.sleep(10)
    source = listing(job_logs(JOBS['list']), 'SRC')
    kubectl(['-n', NAMESPACE, 'delete', 'job', JOBS['list'], '--wait'])
    db = database()
    on_source = [p for p in db['recordings'] if p in source]
    report = {
        'source_claim': args.source,
        'source_files': len(source),
        'source_gib': summarize(source),
        'database_recordings': len(db['recordings']),
        'database_recordings_on_source': len(on_source),
        'database_recordings_on_source_gib': round(sum(source[p][0] for p in on_source) / 2**30, 2),
        'source_files_not_wanted': sum(1 for p in source if not wanted(p, db)),
    }
    print(json.dumps(report, indent=2))
    if args.out:
        Path(args.out).write_text(''.join(f'{p}\t{s}\t{m}\n' for p, (s, m) in sorted(source.items())))


class Watch:
    """Stop rule for the copy, read every 30 seconds.

    Suspend the Job when a voter is NotReady, or on a node holding a copy of
    either claim: etcd logs 10 slow WAL fsyncs in a reading, 5 or more in three
    readings running, or any in two readings running on a node that logged
    none in the hour before the copy; the NVMe is over 85% busy for four
    readings; or a drive reaches 72 C. Four readings with a value missing also
    stop it. Resume after 20 quiet readings, halving the rate from the second
    stop on. Give up, leaving the Job suspended, after the fifth stop, when the
    target volume is not healthy, or after the time limit.
    """

    def __init__(self, args):
        self.job = JOBS['copy']
        self.rate = args.rate_kib
        self.log = open(args.log, 'a') if args.log else None
        self.deadline = time.monotonic() + args.hours * 3600
        nodes = kjson('get', 'nodes', '-l', 'node-role.kubernetes.io/etcd=true')['items']
        self.voters = [n['metadata']['name'] for n in nodes]
        self.by_ip = {a['address']: n['metadata']['name'] for n in nodes
                      for a in n['status']['addresses'] if a['type'] == 'InternalIP'}
        self.target_volume = self.volume(args.target)
        self.copy_nodes = sorted(self.replica_nodes(self.volume(args.source)) |
                                 self.replica_nodes(self.target_volume))
        before = self.prom('max_over_time(freshlab_etcd_slow_wal_fsync_events[1h])')
        self.quiet_nodes = {n for n in self.copy_nodes if before.get(n) == 0}
        self.runs = collections.Counter()
        self.stops, self.quiet, self.suspended = 0, 0, False

    def volume(self, claim):
        return kjson('-n', NAMESPACE, 'get', 'pvc', claim)['spec']['volumeName']

    def replica_nodes(self, volume):
        replicas = kjson('-n', 'longhorn', 'get', 'replicas.longhorn.io', '-l',
                         f'longhornvolume={volume}')['items']
        return {r['spec']['nodeID'] for r in replicas}

    def prom(self, query):
        path = f'{PROMETHEUS}?query={urllib.parse.quote(query)}'
        out = subprocess.run(['kubectl', *(['--context', ARGS.context] if ARGS.context else []),
                              '--request-timeout=30s', 'get', '--raw', path],
                             capture_output=True, text=True)
        try:
            result = json.loads(out.stdout)['data']['result']
        except (ValueError, KeyError):
            return {}
        values = {}
        for series in result:
            instance = series['metric'].get('instance', '')
            node = self.by_ip.get(instance.split(':')[0], instance)
            values[node] = max(values.get(node, 0.0), float(series['value'][1]))
        return values

    def write(self, line):
        line = f'{now()} {line}'
        print(line, flush=True)
        if self.log:
            self.log.write(line + '\n')
            self.log.flush()

    def counted(self, key, hit, needed):
        self.runs[key] = self.runs[key] + 1 if hit else 0
        return self.runs[key] >= needed

    def reason(self):
        nodes = kjson('get', 'nodes')['items']
        ready = {n['metadata']['name']: any(c['type'] == 'Ready' and c['status'] == 'True'
                                            for c in n['status']['conditions']) for n in nodes}
        fsync = self.prom('freshlab_etcd_slow_wal_fsync_events')
        busy = self.prom('max by (instance) '
                         '(rate(node_disk_io_time_seconds_total{device=~"nvme.+"}[2m]))')
        temp = self.prom('max by (instance) (smartctl_device_temperature{temperature_type="current"})')
        robustness = kjson('-n', 'longhorn', 'get', 'volumes.longhorn.io',
                           self.target_volume)['status'].get('robustness')
        self.write(f'rate={self.rate}KiB/s stops={self.stops} suspended={self.suspended} '
                   f'target={robustness} ' + ' '.join(
                       f'{n}:ready={ready.get(n)},fsync={fsync.get(n)},busy={busy.get(n)},'
                       f'temp={temp.get(n)}' for n in self.voters))
        if robustness != 'healthy':
            return 'target volume ' + str(robustness), True
        reasons = [f'{n} not Ready' for n in self.voters if not ready.get(n)]
        for n in self.copy_nodes:
            f, b, t = fsync.get(n), busy.get(n), temp.get(n)
            if self.counted(('missing', n), None in (f, b, t), 4):
                reasons.append(f'{n} readings missing')
            f, b, t = f or 0, b or 0, t or 0
            if f >= 10:
                reasons.append(f'{n} logged {f:.0f} slow WAL fsyncs')
            if self.counted(('fsync', n), f >= 5, 3):
                reasons.append(f'{n} slow WAL fsyncs 5 or more for three readings')
            if n in self.quiet_nodes and self.counted(('first', n), f > 0, 2):
                reasons.append(f'{n} slow WAL fsyncs for two readings')
            if self.counted(('busy', n), b > 0.85, 4):
                reasons.append(f'{n} NVMe over 85% busy for two minutes')
            if t >= 72:
                reasons.append(f'{n} drive at {t:.0f} C')
        return '; '.join(reasons), False

    def run(self):
        self.write(f'watching {self.job}: voters {self.voters}, copy nodes {self.copy_nodes}, '
                   f'quiet before the copy {sorted(self.quiet_nodes)}')
        while True:
            state = job_state(self.job)
            if state in ('succeeded', 'failed'):
                self.write(f'job {state}')
                return 0 if state == 'succeeded' else 3
            if time.monotonic() > self.deadline:
                set_suspend(self.job, True)
                self.write('time limit reached; job left suspended')
                return 5
            reason, fatal = self.reason()
            if reason:
                self.quiet = 0
                if not self.suspended:
                    set_suspend(self.job, True)
                    self.suspended = True
                    self.stops += 1
                    self.write(f'SUSPENDED ({self.stops}): {reason}')
                if fatal:
                    self.write('target volume degraded; job left suspended')
                    return 4
                if self.stops >= 5:
                    self.write('fifth stop; job left suspended')
                    return 2
            elif self.suspended:
                self.quiet += 1
                if self.quiet >= 20:
                    if self.stops >= 2:
                        self.rate = max(MIN_RATE_KIB, self.rate // 2)
                        apply_configmap(self.rate)
                    set_suspend(self.job, False)
                    self.suspended, self.quiet = False, 0
                    self.write(f'RESUMED at {self.rate} KiB/s')
            time.sleep(30)


def cmd_copy(args):
    if frigate_claim() != args.target:
        raise SystemExit(f'Frigate records to {frigate_claim()}, not {args.target}')
    apply_configmap(args.rate_kib)
    if not kubectl(['-n', NAMESPACE, 'get', 'job', JOBS['copy'], '--ignore-not-found']):
        manifest = job_manifest('copy', args.source, args.target, args.retain_days)
        manifest['spec']['suspend'] = True
        kubectl(['apply', '-f', '-'], data=json.dumps(manifest))
    watch = Watch(args)
    set_suspend(JOBS['copy'], False)
    raise SystemExit(watch.run())


def compare(source, target, db):
    """Sort the target's files against the source listing and the database.

    source and target map a path under /media/frigate to (size, mtime).
    """
    copied = {p for p in source if target.get(p) == source[p]}
    listed = [p for p in source if wanted(p, db)]
    result = {
        'missing': sorted(p for p in listed if p not in target),
        'differs': sorted(p for p in source if p in target and target[p] != source[p]),
        'expired': sorted(p for p in copied if not wanted(p, db) and removable(p)),
        # rsync writes each file under ".<name>.XXXXXX" in its folder and renames
        # it when complete, so such a name beside a source file is a cut copy.
        'partial': sorted(p for p in target if (m := re.fullmatch(r'(.*/)?\.(.+)\.[A-Za-z0-9]{6}', p))
                          and (m.group(1) or '') + m.group(2) in source),
    }
    elsewhere = collections.Counter(p.split('/')[1] for p in db['recordings']
                                    if p not in source and p not in target)
    result['report'] = {
        'source_files': len(source),
        'database_recordings': len(db['recordings']),
        'source_files_frigate_lists': len(listed),
        'listed_and_copied_identical': sum(1 for p in listed if p in copied),
        'listed_but_missing_on_target': len(result['missing']),
        'differ_from_source': len(result['differs']),
        'copied_but_no_longer_listed': len(result['expired']),
        'copied_but_no_longer_listed_gib': round(sum(source[p][0] for p in result['expired']) / 2**30, 2),
        'partial_files_on_target': len(result['partial']),
        'database_recordings_on_neither_claim_by_day': dict(sorted(elsewhere.items())),
        'examples_missing': result['missing'][:5],
        'examples_differ': result['differs'][:5],
    }
    return result


def cmd_check(args):
    source = listing(job_logs(JOBS['copy']), 'SRC')
    target = listing(frigate_exec(['sh', '-c', TARGET_SH]), 'DST')
    result = compare(source, target, database())
    print(json.dumps(result['report'], indent=2))
    if args.out:
        Path(args.out).write_text(json.dumps(result, indent=1))
    doomed = result['expired'] + result['partial']
    if args.remove_expired_copies and doomed:
        # Frigate expired the first kind and never wrote the second, so nothing
        # else would ever delete them.
        frigate_exec(['sh', '-c', 'xargs -0 rm -f --'],
                     data=''.join(f'/media/frigate/{p}\0' for p in doomed))
        print(f"removed {len(result['expired'])} expired copies and {len(result['partial'])} partial files")
    return 0 if not result['missing'] and not result['differs'] else 1


def main():
    global ARGS
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument('--context', help='kubectl context (default: the current one)')
    sub = parser.add_subparsers(dest='command', required=True)
    for name in ('inventory', 'copy', 'check'):
        p = sub.add_parser(name)
        if name != 'check':
            p.add_argument('--source', required=True, help='claim to copy from, mounted read-only')
            p.add_argument('--rate-kib', type=int, default=DEFAULT_RATE_KIB,
                           help='rsync --bwlimit, KiB per second (default: %(default)s)')
            p.add_argument('--retain-days', type=int, default=5,
                           help="Frigate's longest alert or detection retention (default: %(default)s)")
        if name == 'inventory':
            p.add_argument('--out', help='write the source listing to this file')
        if name == 'copy':
            p.add_argument('--target', required=True, help='the claim Frigate records to')
            p.add_argument('--hours', type=float, default=8, help='time limit (default: %(default)s)')
            p.add_argument('--log', help='append every reading to this file')
        if name == 'check':
            p.add_argument('--remove-expired-copies', action='store_true',
                           help='delete copies Frigate no longer lists, and partial files')
            p.add_argument('--out', help='write the report and every listed path to this file')
    ARGS = parser.parse_args()
    default_config = ROOT / 'metal/kubeconfig.yaml'
    if default_config.exists():
        os.environ.setdefault('KUBECONFIG', str(default_config))
    handler = {'inventory': cmd_inventory, 'copy': cmd_copy, 'check': cmd_check}[ARGS.command]
    sys.exit(handler(ARGS))


if __name__ == '__main__':
    main()
