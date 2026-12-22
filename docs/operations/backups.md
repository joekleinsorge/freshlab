# Backups and restores

## Architecture

VolSync snapshots selected Longhorn PVCs every six hours and sends encrypted
Restic repositories to a cluster-internal REST service. The REST service writes
to the existing NAS export at `192.168.1.208:/volume1/kube`, beneath its
`restic/` directory.

Every PVC has its own repository and Kubernetes Secret. Repository encryption,
REST authentication, and the REST server password file are stored as
SOPS-encrypted manifests in `freshlab-secrets`.

The default retention is four hourly, seven daily, four weekly, six monthly,
and two yearly snapshots. The NFS PersistentVolume uses the `Retain` reclaim
policy.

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

Run a relevant drill after storage, backup, or database changes. Additional clones
need free Longhorn capacity: Paperless and Immich each request 50 GiB, with the StorageClass's replica overhead.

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
claim back into service. Frigate continues to use its separate interim media
claim; its config backup is still required.

The interim media claim, `frigate-media-interim-replicated`, has no backup: its
recordings are short-lived and are discarded when Frigate returns to the
restored claim. Its `replica_only_volumes` entry still requires two Longhorn
copies on separate nodes, so losing one node does not stop recording.
`scripts/check-cluster-state.py` checks the copies but not a backup, and
`scripts/reconcile-storage-policy.py` raises the replica count like any other
entry. The configuration test fails if the claim Frigate records to has no
such entry. The earlier single-copy claim, `frigate-media-interim`, stays
detached until its recordings age out, then a later change removes it.

The chosen homelab recovery scope is the existing off-node NAS copy. No additional
off-site destination or independent-copy infrastructure is required. Longhorn
replicas are availability copies; the NAS repositories are the restore source.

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
