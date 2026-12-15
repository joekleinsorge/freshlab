# Freshlab stability check, 14 December 2026 EST

Observed around 00:09–00:15 UTC on 15 December. The API answered readyz
repeatedly. Losing either remaining voter risks quorum. Avoid restarts,
load tests and bulk replica rebuilds. No node or volume was changed.

## Host evidence

| Host | Last observation | SMART and thermal evidence |
|---|---|---|
| metal0 | Last lease Dec 13 03:40 UTC, SSH timeout | HW-005 records a Seagate ST500LM034 HDD. Current device and power state unknown. |
| metal1 | Last lease Dec 14 16:03 UTC, SSH timeout | RES-013 records the Patriot P300 upgrade. Current firmware and health unknown. |
| metal2 | Ready, SSH, root 16% used | Patriot M.2 P300 512GB VC403628, 48°C, 16% used endurance, 19 unsafe shutdowns in 23 cycles |
| metal3 | Ready, SSH, root 43% used | Patriot M.2 P300 512GB VC403628, 50°C, 12% used endurance, 9 unsafe shutdowns in 10 cycles |

Both live drives passed SMART with zero critical warnings, media errors,
error log entries, temperature warning minutes and thermal management
transitions. CPU throttle counters read zero. Hardware watchdog state was
active on both. No confirmed machine check, RAM fault, kernel OOM or
physical NVMe reset surfaced in the retained warning samples. Journal
coverage is incomplete and metal2 showed boot clock jumps. Unsafe counts
include abrupt resets and cannot diagnose a PSU. The prior report of
metal0 failing to power on warrants direct power LED, adapter and POST
inspection. Check metal1's console and switch link before intervening.
Capture previous boot journals and SMART before returning either to storage.

[Incident history](../hardware-and-cluster-issues.md) distinguishes several mechanisms.

- September STO-002 documents a replica timeout followed by virtual
  filesystem errors. December 13 at 16:51 UTC metal2 logged sdb buffer
  errors. Its current sd devices are virtual. Historical mappings need
  confirmation before attributing errors to physical media.
- October HW-006 measured 191 PCIe RxErr in a day and 337 ms write await
  on metal2. Link errors are real. The defective component is unproven.
- November NODE-002 records immediate rebuilds, 77–80°C, 30-second
  timeouts and leader election losses. This supports contention as an
  outage amplifier. December NODE-006 also identified a watchdog boot
  configuration fault. No temperature trace establishes the cause of
  the latest two outages.
- December 14 at 19:28 UTC metal2 logged a 2.418 s etcd WAL fdatasync.
  During this check, 24 five-second iostat intervals excluding the boot
  average gave mean/peak interval write await of 5.77/24.66 ms on metal2
  and 7.23/35.75 ms on metal3. No synthetic writes. Both stayed Ready.
  This short sample cannot establish sustained stability or power draw.

## Storage and recovery gates

Longhorn reported 58 volumes. Of 20 attached, 17 requested two replicas,
two requested three and one requested one. Only the last was healthy.
All 20 running replicas were on metal3. Both offline nodes were unavailable
and metal2 had scheduling disabled with eviction requested. Preserve that
exclusion pending investigation of latency. Defaults were two replicas,
100% overprovisioning and one rebuild per node. Instance managers used
706 MiB/53m CPU on metal3 and 242 MiB/41m on metal2. Each requested 840m CPU.
35 detached volumes had unknown robustness. Many are temporary backup
volumes. Inspect ownership before counting or cleaning them.

Three detached volumes were faulted (original Frigate media, RomM assets
and Prometheus). Prometheus also failed scheduling for memory. There were
24 pending pods. Do not rely on an empty alert list. Frigate was running
with interim storage. Protect it separately before any cutover.

61 Longhorn backups reported Completed, but the latest matching copies
for the three faulted volumes dated to October 15. Of 21 VolSync sources,
RomM assets lacked a sync time, original Frigate media was paused, and
Plex and OpenFi exceeded eight hours. Immich Postgres synced Dec 15 00:03
and Paperless Dec 14 18:48 UTC. The latest Immich drill failed at database
inspection and Paperless exceeded the restore deadline. Neither validates
present recoverability. Preserve existing snapshots and repositories.

The December 14 18:17 UTC etcd snapshot ZIPs from metal2 and metal3
passed archive CRC checks and matched their respective NFS mirrors byte
for byte on 192.168.1.208. Both mirror units reported success. This checks
archive integrity only. A disposable VM restore remains outstanding.

1. Restore capacity first. Verify three voters, fresh off-node etcd snapshots,
   stable disk latency and room for a disposable restore. Keep optional
   experiments parked during recovery. Inspect the failed drill Job logs
   on the next run before cleanup.
2. Restore each critical backup to a new isolated PVC, check database
   consistency, application login and sampled document/photo checksums,
   and run scripts/check-restore-drills.py and scripts/check-cluster-state.py.
   Require an independent copy outside the Synology failure domain.
3. Existing NFS PVs for Immich library, budget and restic point at
   192.168.1.208. Verify NAS identity, free space, snapshots and independent
   restore before expanding use. Pilot bulk media on a separate export
   to reduce replicated writes. Keep database files on supported block
   storage. Local disks suit disposable caches but pin workloads to a
   host. For durable local data first demonstrate restore to another node
   within the household downtime budget.
4. For any pilot quiesce the writer, copy and verify, switch one workload
   through Git and retain the old PVC. On rollback stop writes, reconcile
   new data and revert the mount change. Keep Longhorn for experiments.
   Measure wall power and fan noise before changing power management.

## Independent checks

Run from a trusted Mac with verified SSH host keys and the inventory's lab
account. Check addresses against metal/inventories/prod.yml first.

```sh
/usr/bin/python3 scripts/monitor-nodes.py --state "$HOME/Library/Logs/Freshlab" \
  metal0=192.168.1.100 metal1=192.168.1.101 metal2=192.168.1.102 metal3=192.168.1.103
```

The command samples once. Schedule every five minutes with --notify for
macOS change notifications. Inspect status.json and rotated history.log.
The Mac must be awake and on the LAN. SSH availability complements the
existing Kubernetes readiness checks. A counter increase requires a prior
successful sample of the same disk. Boot changes also catch planned reboots.
The Ansible prerequisites collector and Helm rule provide an additional
NVMe signal after deployment. The one-hour comparison requires scrapes
on both sides and can miss long outages. Revert the change and redeploy
to remove the rule and metric.
