# Longhorn replica rebuild recovery

On 2026-10-11, application availability and HTTPS checks passed while multiple
Longhorn volumes were degraded. The smoke test now checks replica health as well
as PVC binding. Detached volumes with unknown robustness are normal; faulted
volumes and active volumes without healthy redundancy fail the check.

The recovery found surplus, never-healthy replacement replicas on several nodes.
With one rebuild allowed per node, stopped replacements blocked the volume
controller from refreshing its engine replica address map. The engines retained
references to replicas from an earlier instance manager. Restarting a manager did
not resolve the dependency.

The [Longhorn volume controller](https://github.com/longhorn/longhorn-manager/blob/v1.12.1/controller/volume_controller.go)
waits for all potentially healthy scheduled replicas to be running before
refreshing the engine map. Remove a surplus replacement only after confirming:

- The volume has a running healthy source replica in engine mode `RW`.
- The candidate has never been healthy, is stopped, and is not an engine source.
- Enough replicas remain to meet the configured count after rebuilding.
- The remaining replicas use distinct nodes where required by anti-affinity.

Do not delete a healthy or sole recoverable replica, a PVC, or a replica directory
to clear this condition. Allow the one-per-node rebuild queue to drain and verify
each volume returns to `healthy`; workload readiness alone is insufficient.

FreshRSS's engine also needed its nonexistent failed replica reference removed
and its running replacement reconnected before rebuilding resumed. This was a
temporary recovery operation, not a change to desired replica counts.

The final FreshRSS retry was queued behind an optional 53 GB Prometheus replica.
Prometheus required one replica and retained its healthy `RW` source. Temporarily
disabling balancing on that volume and removing only its never-healthy `WO`
replacement freed the slot. FreshRSS and Autobrr then recovered; the balancing
override was restored to `ignored`. All active volumes were healthy and the full
cluster and 40-endpoint smoke test passed after recovery.

Manager startup additionally reported that numeric `engine-replica-timeout`
values could not be parsed into the expected map of strings. Helm values now
quote the existing 20-second values so the intended setting can be applied.

## Replica auto-balance is disabled

Longhorn's global `replica-auto-balance` setting is `disabled` (NODE-007 in
the [hardware log](hardware-and-cluster-issues.md)). In Longhorn 1.13.1,
auto-balance counts a copy as present only if its node is ready and
schedulable. A copy on a node that is briefly not ready, unschedulable or
missing its manager pod counted as missing, so auto-balance built a new copy
at once without the 600-second replenishment wait. When the node returned, it
deleted the copy on the fuller disk. On 2026-12-22 every brief drop started a
round of full-size rebuilds. Their writes knocked metal1 NotReady, which
started the next round.

Longhorn still repairs redundancy without auto-balance:

- A copy that fails, for example because its node is gone, is replaced after
  the 600-second wait. If the node returns first, Longhorn reuses that copy and
  fast rebuild copies only the changed data.
- Raising a volume's replica count adds copies.
- Requesting eviction of a node or disk moves its copies and then removes them.

It no longer rebalances on its own:

- A node or disk that returns empty, or a new one, gets copies only from new
  volumes and from replacements of failed copies.
- After a volume's replica count is lowered, its surplus healthy copies stay.

To rebalance one volume, first check that all voters are Ready and have been
stable for at least 30 minutes, and that no rebuild is running. Then set that
volume's `spec.replicaAutoBalance` to `best-effort`. Wait for the new copy to
be healthy and the surplus copy to be gone, and set the field back to
`ignored`. Work on one volume at a time, and watch etcd slow WAL fsyncs and
NVMe temperature on the receiving node. Stop at once if a voter goes NotReady.
This is a temporary recovery operation; Git keeps the global setting
disabled.

## Pause rebuilds during a stall cascade

On 2026-12-24 a stall on metal1 spread to metal2 through Longhorn
(NODE-008 in the [hardware log](hardware-and-cluster-issues.md)). Two
behaviours carry a stall from one voter to the next:

- Longhorn creates its instance-manager pods itself, so they carry the
  Kubernetes default 300-second tolerations for `node.kubernetes.io/unreachable`
  and `node.kubernetes.io/not-ready`. DaemonSet pods tolerate these taints
  indefinitely; instance managers do not. A voter that stays NotReady for
  five minutes loses its instance manager to the taint manager, and every
  replica and engine on it stops. Pods whose volumes are attached there get
  I/O errors.
- A volume that has been degraded for longer than the 600-second
  replenishment wait gets a new, full copy on another node if its old copy
  cannot be reused at that moment. That copy writes onto another P300 NVMe
  that shares its disk with etcd, and that voter can stall in turn.

To stop the next round, pause new rebuilds:

```sh
kubectl -n longhorn patch settings.longhorn.io concurrent-replica-rebuild-per-node-limit \
  --type merge -p '{"value":"0"}'
```

With `0`, Longhorn starts no new rebuild, eviction or data-locality move.
Rebuilds already running finish, and auto-salvage still recovers a faulted
volume from its last good copy. Degraded volumes stay on one copy until the
pause ends, so keep it short. Resume with `"1"` once all three voters have
been Ready for 30 minutes with no minute over 30 slow etcd requests. On
2026-12-25, VolSync backup copies every 15 minutes kept that from happening
for hours, since each one landed on metal1 and spiked slow requests for about
two minutes; copies now go to metal2 and metal3. If the quiet line still
cannot be reached, resume just after a round of copies finishes, and stop the
rebuild as below if a voter goes NotReady or any voter logs over 100 slow
requests a minute for five minutes in a row.

A long pause costs copies. Longhorn deletes a failed copy that has not been
reused within the volume's `staleReplicaTimeout`, 30 minutes on these
volumes, and a pause keeps it from reusing any. During the 2026-12-25 pause,
brief stalls failed copies of 33 small volumes, and Longhorn deleted every one
of them, leaving each volume on a single copy. Resume within half an hour of
a stall that fails copies, or expect each to need a full rebuild later.
Small rebuilds are safe enough to resume under the stop rule: those 33
copies, 7.6 GiB together, rebuilt onto metal1 in 23 minutes with no voter
over 100 slow requests for more than three minutes in a row.
A pause also delays backups: with `offline-replica-rebuilding` on, Longhorn
keeps each degraded detached volume attached on one node to rebuild it, and
a VolSync mover on another node waits for that attachment. Plex's backup
mover waited about 22 minutes for its one-copy cache volume this way.

The pause is a live change on purpose; Git keeps `1`. A longhorn-manager
pod re-reads the `longhorn-default-setting` ConfigMap when it starts or the
ConfigMap changes, and then writes `1` back. A manager restart during the
pause therefore resumes rebuilds at one per node.

A pause does not stop a rebuild that is already running. To stop one, find
the volume's replica in write-only (`WO`) mode in its engine's
`status.replicaModeMap` and delete that replica. The volume keeps serving
from its read-write copy, and the pause keeps Longhorn from starting another
rebuild. On 2026-12-25 this ended a Frigate rebuild onto metal1 that held the
drive 97% busy; a minute later it was 12% busy.

Making a node or disk unschedulable is not a quick way to keep rebuilds off
it. Longhorn reuses a failed copy only on a disk that allows scheduling, so
every failed copy on that disk rebuilds in full on the other nodes.

## Frigate's copies stay off metal1

Frigate's recordings volume `frigate-media-replicated` may keep copies only
on metal2 and metal3. metal1 now holds no copies at all; see
[metal1 holds no copies](#metal1-holds-no-copies).
Frigate writes nearly all of the cluster's Longhorn data, and a single
rebuild of its copy onto metal1 brought back the stall (NODE-008).

- Git tags the metal2 and metal3 Longhorn nodes `frigate-copy` through
  `storageNodes` in `system/longhorn/values.yaml`.
- The claim's `longhorn-frigate-copy` class sets `nodeSelector: frigate-copy`
  and two copies, so Longhorn creates the volume with both copies empty on
  metal2 and metal3. Creating the claim copies nothing.
- Frigate's previous claim, `frigate-media-interim-replicated`, ran on one
  copy on metal2 from 2026-12-25, because its second copy stalled metal3
  (below). Its volume had the same selector, set manually.

- Do not grow Frigate's volume in place. An expansion turns the volume head
  into a snapshot, and the next snapshot cleanup folds it into the snapshot
  below, rewriting the whole head on every copy: about 78 GB on 2026-12-27.
  To change the size, create a new claim of this class, point Frigate at it,
  and copy the old claim's media in with a throttled rsync, as on 2026-12-27:

  ```sh
  scripts/copy-frigate-media.py --context freshlab inventory --source <old claim> --out listing.tsv
  scripts/copy-frigate-media.py --context freshlab copy --source <old claim> --target <new claim> --log copy.log
  scripts/copy-frigate-media.py --context freshlab check [--listing listing.tsv]
  scripts/copy-frigate-media.py --context freshlab check [--listing listing.tsv] --remove-expired-copies
  kubectl --context freshlab -n frigate delete job/frigate-media-copy configmap/frigate-media-copy
  ```

  The copy Job runs on Frigate's node at 10,000 KiB/s. It mounts the old
  claim read-only and never overwrites or deletes on the new one. It copies
  clips first, then recordings newest hour first, so a stopped copy keeps
  the newest footage. Of the recordings it copies only those Frigate's
  database lists when the watcher starts or resumes the Job, so it writes
  none that Frigate has already expired. The Job opts out of Reloader, which
  otherwise deletes and recreates a Job when the watcher rewrites its
  ConfigMap. While it runs, the script reads the nodes and
  Prometheus every 30 seconds and suspends the Job when a voter is NotReady,
  or on a node holding either volume's copies when etcd logs slow WAL fsyncs
  above that node's normal rate, its NVMe stays over 85% busy for two
  minutes, or the drive reaches 72 °C. It resumes after ten quiet minutes,
  halves the rate from the second stop on, and gives up after the fifth.
  Run only one watcher. If it exits, rerun the same copy command rather than
  unsuspending the Job by hand. The Job keeps its stop count and rate; the
  new watcher keeps it suspended for a full quiet interval. If an older Job
  has no checkpoint, confirm it is suspended and use `--recover-stops` and
  `--recover-quiet-node` with the stop count and quiet nodes from its log.
  `check` compares the new claim with the old claim's listing and with
  Frigate's database, and fails if a file Frigate lists is missing or
  differs. A snapshot counts as listed only while its event still has one,
  since Frigate deletes snapshots before their events. Frigate's cleanup
  deletes recordings by database row, so a file it
  expires after the list is read and before the copy reaches it would stay
  on the new claim for good;
  `--remove-expired-copies` deletes those copies and any file rsync left
  unfinished. `check` reads the old claim's listing from the copy Job's log,
  so delete the Job only after the last check. A suspended Job has no pod and
  so no log: for a copy that ends suspended, pass the inventory's listing
  with `--listing`.

  On 2026-12-27 the copy stopped four times in 90 minutes, at 10,000, 5,000
  and 2,500 KiB/s, each time on slow WAL fsyncs on metal2; at the second stop
  metal2 was NotReady for about three minutes. metal2's drive had slowed since
  2026-12-24, its median write rising from 4-5 ms to 7-14 ms, and its etcd
  also logged slow fsyncs with no copy running: from about 23:00 to 04:00 UTC
  most days, and around 02:50, 08:50, 14:50 and 20:50 UTC, when backups run.
  It stayed quiet from 09:00 to 13:00 UTC. The copy was stopped rather than
  risk another stall. The final check matched all 6,240 clips Frigate still
  listed and the newest 1,634 recordings (10.6 GiB), with no mismatches or
  partial files. A copied alert from before the switch played; copied previews
  loaded even for some alerts with no playable video. The check still reported
  10,565 listed recordings (35.7 GiB) missing from the replacement. The copy
  Job and ConfigMap were removed.

  [Retire the detached claim](operations/sre-handoff.md#retire-the-110-gib-frigate-recordings-claim)
  only after checking the copy and confirming that the source is unused.
  Frigate's five-day retention remains unchanged. The old volume has no
  backup, so pruning permanently deletes the footage left only on it. See
  [ADR 0003](adr/0003-retire-frigate-interim-recordings.md) for the decision to
  accept that loss.

- `storageOverProvisioningPercentage` is 120 so the 110 GiB claim fits on
  metal3, which had 56 GiB of scheduling room at 100. On 2026-12-27 the
  130 GiB claim's copy left metal3 about 14 GiB of room at 120. VolSync
  backup copies, which also stay on metal2 and metal3, need that room too.
  Git and the live setting must agree: a longhorn-manager restart writes the
  Git value back.

The selector matters because of how Longhorn 1.13.1 chooses between nodes.
It first keeps the disks that pass the over-provisioning and free-space
checks. If more than one remains, it ranks them by available space minus
reserved minus scheduled, and skips any whose result is smaller than the
replica. On 2026-12-25 that result was 128 GiB on metal1 and below zero on
metal2 and metal3, so every new copy with a choice went to metal1. Frigate's
selector, with hard anti-affinity against its existing copy, leaves a single
candidate, and Longhorn uses it without ranking.

Prometheus's volume runs on one copy, on metal3, for the same reason: its
second copy would have rebuilt onto metal1. Set its `numberOfReplicas` back
to 2 after the drive swap.

A large copy can stall any P300, not only metal1's. On 2026-12-25 Frigate's
77 GiB copy onto metal3 wrote at about 100 MB/s with sub-millisecond waits
for four minutes, reaching about 24 GiB. Then the copy slowed by half, the
drive heated from 57 to 78 °C, and etcd on metal3 logged 220-570 slow
requests a minute until the copy was deleted at 43%. Longhorn 1.13.1's
`replica-rebuilding-bandwidth-limit` and the volume's
`replicaRebuildingBandwidthLimit` apply only to the V2 data engine, so a V1
rebuild cannot be slowed. Keep rebuilds of tens of GiB off every P300 voter
until Longhorn has its own drives.

metal1's drive will not be replaced (ADR 0004). If metal1 later gets a
drive that can take rebuild writes and ADR 0004 is reversed, first remove
Frigate's selector from its live volume
(`-p '{"spec":{"nodeSelector":[]}}'`), then the `frigate-copy` tag. A later
claim of the class would then find no node, so move it to a class without
the selector at its next migration. Drop
the `volsync-copy` requirement from the clone class and then that tag, so
backup copies, drill claims and restore caches may use metal1 again, before
returning the percentage to 100.
Then set `numberOfReplicas` back to 2 on Prometheus's volume, so its second
copy builds on the new drive. None of these steps moves or deletes a copy; they only change where
Longhorn may place the next one and how many it keeps.

## metal1 holds no copies

metal1 is a vote-only etcd member ([ADR 0004](adr/0004-keep-metal1-as-a-vote-only-etcd-member.md)):
cordoned, with no application pods and no Longhorn copies. Git declares its
Longhorn node with `allowScheduling: false` and `evictionRequested: true`,
and `vote_only_nodes` in
[`reliability-policy.json`](operations/reliability-policy.json) makes the
cluster smoke test fail if a copy or an application pod lands there, or if
the node is uncordoned.

Eviction of a node that still holds copies rebuilds all of them at once
onto the other nodes, including metal2's and metal3's P300 drives, which
stall etcd under large rebuilds. Move copies off a node first, one volume at
a time, and only then request eviction:

1. Check that all three voters are Ready, no rebuild or VolSync mover is
   running, no backup starts in the next few minutes, and the receiving
   node's etcd logs fewer than 40 slow requests a minute with its NVMe at
   62 °C or below. Coordinate with any other copy onto the same node; the
   rebuild limit queues a second one behind the first, under the same load.
2. Check the volume has exactly two healthy copies, one on metal1.
3. Raise the volume's `numberOfReplicas` to 3. metal1 is cordoned and
   `disable-scheduling-on-cordoned-node` is on, so the new copy goes to a
   node without a copy, metal0, metal2 or metal3. A detached volume rebuilds
   offline (`offline-replica-rebuilding`); Longhorn attaches it briefly and
   detaches it again.
4. When the new copy is healthy and the engine shows no `WO` replica, set
   `numberOfReplicas` back to 2 and delete the metal1 copy. The volume never
   runs on fewer than two copies.
5. Stop if a voter goes NotReady, the receiving node logs over 100 slow etcd
   requests a minute for three minutes in a row, or its NVMe reaches 70 °C:
   delete the copy being built and set the count back to 2.

If metal1 freezes while it still holds a copy, Longhorn rebuilds that copy
elsewhere after its replenishment wait. While only two voters are up, set a
large detached volume's `offlineRebuilding` to `disabled` so it keeps its
one healthy copy and does not rebuild at full speed onto a voter's drive;
set it back to `ignored` once its new copy is built. Before letting it
rebuild, make sure metal1's Longhorn node reads `allowScheduling: false`, so
Longhorn builds a new copy elsewhere instead of reusing the failed one on
metal1. Delete the failed metal1 copy once the new one is healthy.

Longhorn never cleans up stale copy directories on metal1. While a node has
`evictionRequested: true`, Longhorn 1.13 stops looking for orphaned replica
directories on it and deletes their orphan records without deleting the data,
and cordoned metal1 runs no instance manager that could delete them. A copy
deleted while metal1 was down therefore stays on its disk until removed by
hand: 18 directories, 12.2 GiB, from the 2026-12-27 freeze were found on
2027-01-02.
To check, compare metal1's directories with the replica records:

```sh
pod=$(kubectl --context freshlab -n longhorn get pods -l app=longhorn-manager \
  --field-selector spec.nodeName=metal1 -o name)
kubectl --context freshlab -n longhorn exec "$pod" -c longhorn-manager -- \
  ls /var/lib/longhorn/replicas
kubectl --context freshlab -n longhorn get replicas.longhorn.io \
  -o custom-columns=NODE:.spec.nodeID,DIR:.spec.dataDirectoryName
```

Remove a directory, one at a time with `rm -rf` in the same pod, only when no
replica record names it and its volume has two good copies elsewhere whose
newest snapshot is newer than the directory's last write and shares its
snapshot chain.

A VolSync cache needs no rebuild: replace it as in
[Replace a legacy Restic source cache](operations/backups.md#replace-a-legacy-restic-source-cache).
A Direct mover for an application scaled to zero stays Pending, because it
must run beside the application's pod, and holds its cache open. On
2026-12-28 deleting the cache claim and then that mover's Job, after
matching both owners to the `ReplicationSource`, removed the old cache
within seconds; VolSync recreated the Job and an empty one-copy cache on
`longhorn-volsync-clone` at once, and the new mover waits for the
application as before.
