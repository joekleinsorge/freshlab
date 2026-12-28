# Backups and restores

## Architecture

VolSync snapshots selected Longhorn PVCs every six hours and sends encrypted
Restic repositories to a cluster-internal REST service. The REST service writes
to the existing NAS export at `192.168.1.208:/volume1/kube`, beneath its
`restic/` directory.

Most sources use `copyMethod: Snapshot`. VolSync takes a local Longhorn
snapshot (`longhorn-snap`), copies it into a temporary claim, and backs up that
point-in-time copy. The temporary claim uses `longhorn-volsync-clone`, a
one-replica class with reclaim policy `Delete`, so Longhorn writes each copy
once. With the source's two-replica class it then rebuilt the whole copy onto a
second node, and when that rebuild landed on metal1 the writes stalled etcd and
the node went NotReady (2026-12-24). While metal1 holds no copies (ADR 0004) the
class also requires the Longhorn node tag `volsync-copy`, which only metal2 and metal3
carry (`system/longhorn` `storageNodes`). Without it Longhorn put every single
copy on metal1, the only disk with unscheduled space, and the copies measured
there pushed etcd's slow requests to 300-480 a minute on all three voters
(2026-12-25). A copy's claim size must fit under Longhorn's over-provisioning
limit on metal2 or metal3: `storageMaximum` minus `storageReserved`, times the
`storage-over-provisioning-percentage` setting, minus `storageScheduled`, read
from `kubectl -n longhorn get nodes.longhorn.io -o yaml`. A copy that fits
neither stays unscheduled and its backup waits, rather than writing to metal1.
Snapshot movers also require metal2 or metal3 for their CPU and memory. This
mover rule does not change the snapshot copy class; OpenFi's source is managed
by its app chart and declares the same mover and cache placement separately.

Plex (`pms-config-plex-0`) and Jellyfin (`jellyfin-config`) configuration use
`copyMethod: Direct`: the mover runs on the app's node and reads the live claim,
so no copy is written. A Direct backup is not point-in-time, and a SQLite
database can be captured mid-write. Plex's own scheduled "Backup database" task
(on by default) writes dated copies of its databases every three days beside the
live files, so every backup also holds a consistent copy at most three days old.
Jellyfin keeps no such copy. A Direct mover can only schedule on the node where
the app runs, so its memory request must fit beside the app. Plex's mover
requests 512Mi, above the 295 MiB peak of its runs from 2026-12-19 to
2026-12-24, and keeps a 6Gi limit for Restic's 14-day prune; at 2Gi it stayed
Pending on metal1.

Every PVC has its own repository and Kubernetes Secret. Repository encryption,
REST authentication, and the REST server password file are stored as
SOPS-encrypted manifests in `freshlab-secrets`.

The default retention is four hourly, seven daily, four weekly, six monthly,
and two yearly snapshots. The NFS PersistentVolume uses the `Retain` reclaim
policy.

## Replace a legacy Restic source cache

Every source, including Direct sources, sets `cacheStorageClassName` to
`longhorn-volsync-clone`. An existing `volsync-src-<source>-cache` claim keeps
its original class because VolSync only sets it at creation. The cache holds
rebuildable Restic metadata; replacing it does not change the source claim,
snapshot policy or repository. The next backup rebuilds the metadata from the
repository and can take longer. Caches are 1 GiB unless `cacheCapacity` says
otherwise (Plex uses 5 GiB). If neither eligible disk can fit a new cache, or
its sole replica is unavailable, that source's backup waits.

1. In an approved maintenance window, confirm the API and etcd report ready
   and all three voters are Ready. Check Longhorn health and disk capacity on
   metal2 and metal3. After Argo CD reconciles, verify the live source's
   `cacheStorageClassName` and mover affinity. If a field did not reconcile,
   investigate its managed-field ownership before deleting any claim.
2. For one source at a time, match the cache's owner UID to the live
   `ReplicationSource`. Trace the cache claim to its bound PV and Longhorn
   volume, and check the PV's `Delete` reclaim policy. Skip caches already
   on the new class only after confirming their replica placement. Never
   delete the source data claim, a snapshot copy, or the `ReplicationSource`.
   Work near the next scheduled backup and do not interrupt a running mover.
3. Delete only the identified legacy cache. If a waiting mover holds it
   open, remove only that verified waiting mover's Job with approval, after
   matching its owner to the `ReplicationSource`; VolSync recreates the Job.
   Do not force PVC protection. VolSync allocates a new cache once it reaches cache setup
   in a backup run, after the source data or snapshot copy is ready.
4. Before proceeding to the next source, verify the replacement claim is Bound
   on the new class, the old PV and Longhorn volume are gone, and the new volume
   has one healthy replica on metal2 or metal3. Verify the application claim and
   repository reference did not change. Stop on any failed check or health
   regression. Check backup status after the next scheduled run; do not start
   every backup together to populate the caches.

## Check backup health

A completed `spec.trigger.manual` overrides the cron schedule even when
`spec.trigger.schedule` is still set. After a one-shot backup completes, remove
only that manual trigger to restore recurring backups. The health policy reports
completed overrides immediately. To recover a backlog without starting every
snapshot export together:

```shell
python3 scripts/resume-backup-schedules.py
python3 scripts/resume-backup-schedules.py --apply --limit 2
```

Wait for each batch to finish before repeating. The helper skips active,
unfinished, paused, and unscheduled sources. Resource-version and trigger-value
tests prevent it from removing a newer operator request. Do not remove restic
locks while their owning mover is still running.

```shell
make backup-status
kubectl -n restic-rest-server logs deployment/restic-rest-server
```

`LAST` should advance and `RESULT` should report `Successful`. Alerting should
treat a stale `lastSyncTime` as a failed backup even when VolSync is healthy.

## Restore safely

Restores always create a new PVC. They never replace the source automatically.

```shell
make restore \
  NAMESPACE=paperless \
  SOURCE_PVC=paperless-data \
  RESTORE_PVC=paperless-data-restore-example \
  CAPACITY=50Gi
```

The restored claim uses the two-replica `longhorn` class unless the workflow's
`storage-class` parameter names another. Its restic cache, a 1 GiB claim that
lives as long as the `ReplicationDestination`, always uses
`longhorn-volsync-clone`, so it stays off metal1 (see
[Restore drills](#restore-drills)).

After the workflow succeeds:

1. Mount the restored PVC in a temporary pod and inspect it.
2. Stop the application before switching its workload to the restored PVC.
3. Start the application and perform an application-level integrity check.
4. Keep the original PVC until the recovery has been verified.
5. Remove the completed `ReplicationDestination` after closing the recovery.

Database volumes are crash-consistent filesystem snapshots. Add native logical
dumps if transaction-consistent recovery becomes a requirement.

## Restore drills

Two monthly CronWorkflows restore into unique disposable PVCs, using the
existing NAS repositories. They run at 14:17 America/New_York on separate days:

| Application | Day | Verification |
|---|---|---|
| Paperless | 2 | SQLite integrity, application tables, and every referenced document original |
| Immich PostgreSQL | 3 | PostgreSQL 18 crash recovery, Immich tables, and a full logical dump |

Both share one Argo mutex, including manually submitted runs. Each gets only
namespace-scoped PVC, ReplicationDestination, and Job permissions. A validation
Job mounts only its restored clone. It has no API credential or network egress;
PostgreSQL listens on a Unix socket only. Cleanup removes the uniquely named Job,
ReplicationDestination, and PVC even after failure. The original PVC is retained.
These drills do not verify Immich's separate NFS photo library.

The GitHub verification workflow runs daily and requires the latest run of every
declared drill to have succeeded within 35 days. A newer failure overrides an
older success. Start an actual drill from an authorized workstation with:

```shell
python3 scripts/run-restore-drill.py --application paperless
python3 scripts/run-restore-drill.py --application immich
```

Run a relevant drill after storage, backup, or database changes. Each drill
restores into a 10 GiB claim on `longhorn-volsync-clone`, the one-replica class
the backup copies use, so its one replica lands on metal2 or metal3 and Longhorn
deletes the volume with the claim. Every restore's `ReplicationDestination`,
the drills' and `freshlab-volsync-restore`'s, puts its 1 GiB restic cache on the
same class (`disposableStorageClassName` in `system/argo-workflows-ops`).
Without `cacheStorageClassName` VolSync makes the cache on the cluster default
class, and the Plex drill's cache got a replica on metal1 (2026-12-26). The
claim must fit under the over-provisioning limit on metal2 or metal3, as for
the backup copies above. One that fits neither stays unscheduled, and the drill
fails at its 90-minute deadline instead of writing to metal1. The backups of
2026-12-26 held about 50 MiB for Paperless and 1.9 GiB for Immich's database.
The drill claim only needs to hold the restored data, not the full source PVC;
10 GiB gives those restores room while reducing the space needed for placement.
A restore that grows beyond the claim's capacity will fail.

### Plex and Jellyfin drill (manual)

Run this after a storage, backup or database change to Plex or Jellyfin
configuration, to show that a backup of the live claim restores to a usable
database. It is not scheduled. The
[first run](sre-handoff.md#plex-and-jellyfin-restore-drill-2026-12-26-utc)
restored both Direct backups.

1. Pick a quiet window: all voters Ready, no Longhorn rebuild, no other backup
   running, and not the first three minutes of an odd UTC hour, when
   Prometheus compacts through a replica on metal1.
2. Restore the latest snapshot into a disposable one-replica claim. For
   Jellyfin use `jellyfin`, `jellyfin-config`, `10Gi` and user and group `1000`.

   ```shell
   argo submit --namespace argocd \
     --from clusterworkflowtemplate/freshlab-volsync-restore \
     -p namespace=plex -p source-pvc=pms-config-plex-0 \
     -p restore-pvc=pms-config-drill-YYYYMMDD -p capacity=25Gi \
     -p storage-class=longhorn-volsync-clone \
     -p mover-user=911 -p mover-group=911 --watch
   ```

   Without the `argo` CLI, create a `Workflow` in `argocd` whose
   `workflowTemplateRef` names `freshlab-volsync-restore` with
   `clusterScope: true`, and pass the same parameters.
3. The restore writes the whole claim (about 12 GiB for Plex) once. The
   class keeps the drill volume's replica on metal2 or metal3, and the
   template puts the restic cache on the same class; check both volumes'
   nodes as soon as the claims bind, and stop the workflow if either is
   anywhere else.
   If the replica stays unscheduled, neither node has room for the claim's
   size. Stop the drill if a voter goes NotReady. Also stop it if a voter's
   `freshlab_etcd_slow_wal_fsync_events` or NVMe temperature in Prometheus
   climbs well past its level before the drill; the first run stopped at 20
   events or 70 °C on two readings in a row.
4. Mount only the restored claim, read-only, in a temporary pod with no API
   token. A temporary NetworkPolicy that selects only that pod and allows no
   ingress or egress gives it no network. The claim is read-only, so copy
   each database with its `-wal` file, but not `-shm`, to the pod's scratch
   space and check the copy; opening it replays the WAL as the app would on
   first start. For Plex, run `PRAGMA integrity_check` with `Plex SQLite`
   from Plex's own image, as user 911, on `com.plexapp.plugins.library.db`
   and `com.plexapp.plugins.library.blobs.db` under
   `Plug-in Support/Databases`. If the live files fail, check that the
   newest dated copy beside them passes; that copy is the recovery point.
   For Jellyfin, check `data/jellyfin.db` the same way with Python's
   `sqlite3` module, as user 1000.
5. Delete the `ReplicationDestination`, the pod, the network policy and the
   drill claim; the class deletes the Longhorn volume. Leave the original
   claims untouched. Record the result and the backup it came from in the
   SRE handoff.

Important PVCs, required replicas, and maximum backup ages are declared in
`reliability-policy.json`. `scripts/check-cluster-state.py` detects missing,
paused, stale, failed, or incorrectly targeted backup sources. New backup sources
start paused until their first backup is admitted serially. A paused required
source deliberately fails the policy. Commit its unpaused state after success.

The old Prometheus database and Frigate recording archive remain detached on
metal0's disk. The `preserved_offline_claims` entries keep their identities in
view without claiming they are usable or backed up. Do not delete the claim,
PV, volume, or only replica to make a health check pass. Restore historical data
to a separate claim, and remove the exception before putting the preserved
claim back into service. Frigate records to a separate active media claim;
its config backup is still required.

The chosen homelab recovery scope is the existing off-node NAS copy. No additional
off-site destination or independent-copy infrastructure is required. Longhorn
replicas are availability copies; the NAS repositories are the restore source.

### Frigate recording backup policy

Frigate records to the 130 GiB `frigate-media-replicated` claim without a
recurring media backup. A previous Direct media backup stalled a control-plane
node, and a Snapshot backup would write another large copy. Keep the separate
`frigate-config` backup enabled. The `replica_only_volumes` entry requires two
independent Longhorn copies, but losing all copies means losing current
recordings. The retired `frigate-media-interim-replicated` claim has no backup;
its uncopied recordings cannot be recovered after deletion. Do not switch
recording back to the detached archive on node recovery.

The retired `frigate-media` source pointed at `frigate-media-restore-20261003`.
Argo CD prunes only the source; Kubernetes garbage-collects its owned mover
Job and disposable cache. Neither recording claim nor the historical NAS
repository and its Secret are owned by the source. Removing it does not delete
or refresh the archived snapshots.

For footage in the historical repository, use the Argo restore workflow directly.
`make restore` looks up a live ReplicationSource for mover identity and cannot be
used for this retired source. Here `source-pvc` names the repository Secret
prefix, not a claim to mount. For an authorized recovery, verify free capacity
and a quiet cluster before restoring into a new claim, never the active one:

```shell
argo submit --namespace argocd \
  --from clusterworkflowtemplate/freshlab-volsync-restore \
  -p namespace=frigate -p source-pvc=frigate-media \
  -p restore-pvc=frigate-media-archive-recovery -p capacity=150Gi \
  -p storage-class=longhorn-volsync-clone --watch
```

This restores only the archived backup, not recent recordings. Check the
restored data before any workload switch, and keep the active claim and detached
archive. Do not resume a recording backup by re-enabling the retired source;
reconsider only with a validated plan for storage load and a separate repository.

## Isolated etcd recovery drill

Use `metal/etcd-restore-drill.yml` with a **separate inventory** containing exactly
one disposable Linux VM in the `recovery_drill` group. Preinstall the version of
`k3s` pinned in `metal/roles/k3s/defaults/main.yml`, plus `unshare` and `ip`.
Do not install/configure a k3s service on that VM. Copy an existing off-node etcd
snapshot and its matching server token to protected, uncommitted local files.

```shell
ansible-playbook -i /tmp/recovery-inventory.yml metal/etcd-restore-drill.yml \
  -e etcd_drill_snapshot_file=/tmp/etcd-snapshot \
  -e etcd_drill_token_file=/tmp/k3s-server-token
```

The playbook rejects Freshlab hostnames and existing k3s directories. It restores
inside a private Linux network namespace with only loopback, a separate data
directory, no agent, and no scheduler/workload controllers. Success requires a
ready restored API and nonempty Argo CD applications. An empty new cluster cannot
pass. Temporary snapshot/token copies, recovered credentials, and logs are
removed afterward; remove the operator's temporary input files too.

This is an explicit manual drill, not a scheduled cluster-reset operation.
A passing application restore does not count as an etcd restore result.
