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
Of the recordings it copies only those Frigate's database lists when the Job
starts or resumes; one Frigate has already expired would only be deleted again.
See docs/longhorn-rebuild-recovery.md#frigates-copies-stay-off-metal1.
"""
import argparse
import collections
import datetime
import json
import os
from pathlib import Path
import re
import signal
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
STOP_LIMIT = 5
QUIET_READINGS = 20
QUIET_SECONDS = 600
CHECKPOINT = 'freshlab.kleinsorge.dev/media-copy-watch'

# Runs in the Job. The listing comes first: check compares the target with it,
# and the source is mounted read-only, so it stays true. PID 1 forwards SIGTERM
# to every rsync process so that a suspended Job leaves no partial file behind.
# COPY_ROOT is empty in the Job; a test runs the script under a scratch folder.
COPY_SH = r'''#!/bin/bash
set -euo pipefail
trap 'kill -TERM -1 2>/dev/null; wait; exit 143' TERM
src=${COPY_ROOT:-}/source/frigate
dst=${COPY_ROOT:-}/target/frigate
scripts=${COPY_ROOT:-}/scripts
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
[[ -f $scripts/recordings ]] || { log "no recordings list in $scripts"; exit 1; }
tmp=$(mktemp -d)
copy() {
  mkdir -p "$dst/$1"
  rsync -a --ignore-existing --stats --bwlimit="$(cat "$scripts/bwlimit-kib")" \
    --exclude=/preview_restart_cache/ "${@:2}" "$src/$1/" "$dst/$1/" >"$tmp/rsync.out" &
  wait $!
  log "copied $1 at $(cat "$scripts/bwlimit-kib") KiB/s:" \
    "$(grep -E '^(Number of regular files transferred|Total transferred file size)' "$tmp/rsync.out" | tr '\n' ' ')"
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
    # rsync fails on a listed name the source lacks, such as a segment
    # Frigate wrote to the new claim after the switch.
    : >"$tmp/files"
    while IFS= read -r f; do
      if [[ -f recordings/$day/$hour/$f ]]; then printf '%s\n' "$f" >>"$tmp/files"; fi
    done < <(sed -n "s|^$day/$hour/||p" "$scripts/recordings")
    if [[ ! -s $tmp/files ]]; then
      log "skipped recordings/$day/$hour: Frigate lists none of it"
      continue
    fi
    copy "recordings/$day/$hour" --files-from="$tmp/files"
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
    "events": q("select id, has_snapshot from event"),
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
        'metadata': {'name': JOBS[mode], 'namespace': NAMESPACE, 'labels': labels,
                     # Reloader (autoReloadAll) reloads a Job on a ConfigMap
                     # change by deleting and recreating it, which raced the
                     # watcher's resume on 2026-12-27.
                     'annotations': {'reloader.stakater.com/auto': 'false'}},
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
    # The recordings list is about 650 KB for five days of retention, past the
    # 256 KiB of annotations kubectl apply would keep a copy in, so the
    # ConfigMap is replaced whole.
    recordings = ''.join(f'{p[len("recordings/"):]}\n' for p in sorted(database()['recordings']))
    manifest = {'apiVersion': 'v1', 'kind': 'ConfigMap',
                'metadata': {'name': CONFIGMAP, 'namespace': NAMESPACE},
                'data': {'copy.sh': COPY_SH, 'bwlimit-kib': str(rate_kib), 'recordings': recordings}}
    exists = kubectl(['-n', NAMESPACE, 'get', 'configmap', CONFIGMAP, '--ignore-not-found', '-o', 'name'])
    kubectl(['replace' if exists else 'create', '-f', '-'], data=json.dumps(manifest))


def job_phase(job):
    status = job.get('status', {})
    for condition in status.get('conditions', []):
        if condition['type'] in ('Complete', 'SuccessCriteriaMet') and condition['status'] == 'True':
            return 'succeeded'
        if condition['type'] == 'Failed' and condition['status'] == 'True':
            return 'failed'
    return 'suspended' if job['spec'].get('suspend') else 'running'


def job_state(name):
    return job_phase(kjson('-n', NAMESPACE, 'get', 'job', name))


def set_suspend(name, value, checkpoint=None):
    patch = {'spec': {'suspend': value}}
    if checkpoint is not None:
        patch['metadata'] = {'annotations': {CHECKPOINT: json.dumps(checkpoint)}}
    kubectl(['-n', NAMESPACE, 'patch', 'job', name, '--type', 'merge', '-p', json.dumps(patch)])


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


def write_listing(path, files):
    Path(path).write_text(''.join(f'{p}\t{s}\t{m}\n' for p, (s, m) in sorted(files.items())))


def read_listing(path):
    rows = (line.split('\t') for line in Path(path).read_text().splitlines())
    return {p: (int(s), int(m)) for p, s, m in rows}


def database():
    data = json.loads(frigate_exec(['python3', '-'], data=DB_PY))
    rel = lambda p: p[len('/media/frigate/'):] if p and p.startswith('/media/frigate/') else None
    return {
        'recordings': {rel(p): start for p, start in data['recordings'] if rel(p)},
        'event_ids': {i for i, _ in data['events']},
        # Frigate deletes an event's snapshot before the event when snapshot
        # retention is the shorter one, and clears has_snapshot.
        'snapshot_ids': {i for i, has_snapshot in data['events'] if has_snapshot},
        'paths': {rel(r[0]) for key in ('review', 'previews', 'exports') for r in data[key] if rel(r[0])},
    }


def clip_kind(path):
    """Frigate's own clip files, by name; anything else is never removed."""
    name = path.rsplit('/', 1)[-1]
    if path.startswith(('clips/review/', 'clips/previews/')):
        return 'path'
    if re.fullmatch(r'clips/[^/]+-\d+\.\d+-[a-z0-9]+(-clean)?\.(jpg|png|webp)', path) or \
            re.fullmatch(r'clips/thumbs/[^/]+/\d+\.\d+-[a-z0-9]+\.webp', path):
        kind = 'thumb' if path.startswith('clips/thumbs/') else 'snapshot'
        return kind, re.search(r'\d+\.\d+-[a-z0-9]+', name).group(0)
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
    if kind == 'path':
        return False
    return kind[1] in db['snapshot_ids' if kind[0] == 'snapshot' else 'event_ids']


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
        write_listing(args.out, source)


class Watch:
    """Stop rule for the copy, read every 30 seconds.

    Suspend the Job when a voter is NotReady, or on a node holding a copy of
    either claim: etcd logs 10 slow WAL fsyncs in a reading, 5 or more in three
    readings running, or any in two readings running on a node that logged
    none in the hour before the copy; the NVMe is over 85% busy for four
    readings; or a drive reaches 72 C. Four readings with a value missing also
    stop it. Resume after 20 quiet readings over at least ten minutes, halving
    the rate from the second stop on. Give up, leaving the Job suspended,
    after the fifth stop, when the target volume is not healthy, or after the
    time limit.
    """

    def __init__(self, args, checkpoint, started):
        self.job = JOBS['copy']
        self.checkpoint = checkpoint
        self.log = Path(args.log) if args.log else None
        self.deadline = started + args.hours * 3600
        nodes = kjson('get', 'nodes', '-l', 'node-role.kubernetes.io/etcd=true')['items']
        self.voters = [n['metadata']['name'] for n in nodes]
        self.by_ip = {a['address']: n['metadata']['name'] for n in nodes
                      for a in n['status']['addresses'] if a['type'] == 'InternalIP'}
        self.target_volume = self.volume(args.target)
        self.copy_nodes = sorted(self.replica_nodes(self.volume(args.source)) |
                                 self.replica_nodes(self.target_volume))
        if self.checkpoint is None:
            before = self.prom('max_over_time(freshlab_etcd_slow_wal_fsync_events[1h])')
            self.checkpoint = {'rate': args.rate_kib, 'stops': 0, 'reduce': False,
                               'quiet_nodes': [n for n in self.copy_nodes if before.get(n) == 0]}
        self.runs = collections.Counter()
        self.reset_quiet()
        self.suspended = True

    def reset_quiet(self):
        self.quiet = 0
        self.quiet_since = None

    def suspend_for_health(self, reason):
        stops = self.checkpoint['stops'] + 1
        checkpoint = {**self.checkpoint, 'stops': stops, 'reduce': stops >= 2}
        set_suspend(self.job, True, checkpoint)
        self.checkpoint, self.suspended = checkpoint, True
        self.write(f'SUSPENDED ({stops}): {reason}')

    def resume_if_quiet(self, reading_at, fresh=False):
        if self.checkpoint['stops'] >= STOP_LIMIT:
            return
        if self.quiet_since is None:
            self.quiet_since = reading_at
        self.quiet += 1
        if not fresh and (self.quiet < QUIET_READINGS or reading_at - self.quiet_since < QUIET_SECONDS):
            return
        rate = self.checkpoint['rate']
        if self.checkpoint['reduce']:
            rate = max(MIN_RATE_KIB, rate // 2)
        # The new pod copies from this list, so it is read again at every resume.
        apply_configmap(rate)
        checkpoint = {**self.checkpoint, 'rate': rate, 'reduce': False}
        set_suspend(self.job, False, checkpoint)
        self.checkpoint, self.suspended = checkpoint, False
        self.reset_quiet()
        self.write(f'{"STARTED" if fresh else "RESUMED"} at {rate} KiB/s')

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
            with self.log.open('a') as log:
                print(line, file=log)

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
        self.write(f'rate={self.checkpoint["rate"]}KiB/s stops={self.checkpoint["stops"]} '
                   f'suspended={self.suspended} target={robustness} ' + ' '.join(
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
            if n in self.checkpoint['quiet_nodes'] and self.counted(('first', n), f > 0, 2):
                reasons.append(f'{n} slow WAL fsyncs for two readings')
            if self.counted(('busy', n), b > 0.85, 4):
                reasons.append(f'{n} NVMe over 85% busy for two minutes')
            if t >= 72:
                reasons.append(f'{n} drive at {t:.0f} C')
        return '; '.join(reasons), False

    def run(self, fresh):
        self.write(f'watching {self.job}: voters {self.voters}, copy nodes {self.copy_nodes}, '
                   f'quiet before the copy {self.checkpoint["quiet_nodes"]}, stops={self.checkpoint["stops"]}')
        while True:
            state = job_state(self.job)
            if state in ('succeeded', 'failed'):
                self.suspended = True
                self.write(f'job {state}')
                return 0 if state == 'succeeded' else 3
            if time.time() > self.deadline:
                self.write('time limit reached; job left suspended')
                return 5
            if self.checkpoint['stops'] >= STOP_LIMIT:
                self.write('fifth stop; job left suspended')
                return 2
            reason, fatal = self.reason()
            if reason:
                self.reset_quiet()
                if not self.suspended:
                    self.suspend_for_health(reason)
                if fatal:
                    self.write('target volume degraded; job left suspended')
                    return 4
            elif self.suspended:
                self.resume_if_quiet(time.monotonic(), fresh=fresh)
            fresh = False
            time.sleep(30)


def existing_checkpoint(job, args):
    claims = {v['name']: v['persistentVolumeClaim']['claimName']
              for v in job['spec']['template']['spec']['volumes'] if 'persistentVolumeClaim' in v}
    if claims != {'source': args.source, 'target': args.target}:
        raise SystemExit('existing copy Job does not use the requested claims')
    saved = job['metadata'].get('annotations', {}).get(CHECKPOINT)
    if saved is not None:
        if args.recover_stops is not None:
            raise SystemExit('the existing copy Job already has a checkpoint')
        return json.loads(saved)
    if job_phase(job) != 'suspended' or args.recover_stops is None:
        raise SystemExit('a legacy Job must be suspended and recovered with its recorded stop count')
    rate = int(kjson('-n', NAMESPACE, 'get', 'configmap', CONFIGMAP)['data']['bwlimit-kib'])
    return {'rate': rate, 'stops': args.recover_stops, 'reduce': args.recover_stops >= 2,
            'quiet_nodes': args.recover_quiet_node}


def cmd_copy(args):
    claim = frigate_claim()
    if claim != args.target or args.source == args.target:
        raise SystemExit(f'Frigate records to {claim}; copy requires that target and a different source')
    name = JOBS['copy']
    raw = kubectl(['-n', NAMESPACE, 'get', 'job', name, '--ignore-not-found', '-o', 'json'])
    if args.recover_quiet_node and args.recover_stops is None:
        raise SystemExit('--recover-quiet-node requires --recover-stops')
    if raw:
        job = json.loads(raw)
        phase = job_phase(job)
        if phase in ('succeeded', 'failed'):
            print(f'job {phase}')
            return 0 if phase == 'succeeded' else 3
        checkpoint = existing_checkpoint(job, args)
        # A replacement watcher cannot know what happened between readings.
        set_suspend(name, True, checkpoint)
        started = datetime.datetime.fromisoformat(job['metadata']['creationTimestamp']).timestamp()
    else:
        if args.recover_stops is not None:
            raise SystemExit('no suspended legacy Job to recover')
        checkpoint, started = None, time.time()
    watch = Watch(args, checkpoint, started)
    if not raw:
        manifest = job_manifest('copy', args.source, args.target, args.retain_days)
        manifest['spec']['suspend'] = True
        manifest['metadata']['annotations'][CHECKPOINT] = json.dumps(watch.checkpoint)
        kubectl(['create', '-f', '-'], data=json.dumps(manifest))

    def interrupted(signum, _frame):
        raise SystemExit(128 + signum)

    for sig in (signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, interrupted)
    try:
        return watch.run(fresh=not raw)
    finally:
        if job_state(name) == 'running':
            set_suspend(name, True)
            watch.write('watch ended; job left suspended')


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
    # A suspended Job has no pod left, and so no log to read the listing from.
    source = read_listing(args.listing) if args.listing else listing(job_logs(JOBS['copy']), 'SRC')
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
            p.add_argument('--recover-stops', type=int, choices=range(STOP_LIMIT + 1),
                           help='recorded stop count, only for a suspended Job without a checkpoint')
            p.add_argument('--recover-quiet-node', action='append', default=[],
                           help='node logged as quiet before the copy; repeat for legacy recovery')
        if name == 'check':
            p.add_argument('--remove-expired-copies', action='store_true',
                           help='delete copies Frigate no longer lists, and partial files')
            p.add_argument('--listing', help="the inventory's --out file, for a copy whose Job has no pod left")
            p.add_argument('--out', help='write the report and every listed path to this file')
    ARGS = parser.parse_args()
    default_config = ROOT / 'metal/kubeconfig.yaml'
    if default_config.exists():
        os.environ.setdefault('KUBECONFIG', str(default_config))
    handler = {'inventory': cmd_inventory, 'copy': cmd_copy, 'check': cmd_check}[ARGS.command]
    sys.exit(handler(ARGS))


if __name__ == '__main__':
    main()
