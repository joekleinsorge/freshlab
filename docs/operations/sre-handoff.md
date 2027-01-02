# Freshlab SRE handoff

Maintain household services on k3s alongside enterprise tooling. The operating
skill lives in [.agents/skills/freshlab-sre](../../.agents/skills/freshlab-sre/SKILL.md).
Check the current state before acting on a dated observation.

## Shift start

From the repository root, use the same Freshlab kubeconfig for all checks.
Verify the context and intended server before querying workloads.

```sh
kubectl config current-context  # expect freshlab
export KUBECONFIG="${KUBECONFIG:-$HOME/.kube/config}"
kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}{"\n"}'
kubectl get --raw='/readyz?verbose'
kubectl get nodes -o wide
kubectl get lease -n kube-node-lease
python3 scripts/sre-audit.py --record
python3 scripts/check-cluster-state.py
python3 scripts/check-failure-capacity.py
python3 scripts/check-restore-drills.py
./scripts/cluster-smoke-test
```

Run independently so a red check does not prevent later diagnostics. The
audit only reads the cluster. Without --record it prints counts. With it,
the script replaces latest_audit in the ignored freshlab-incidents.local.json
beside this file, retaining manual entries and up to 100 count summaries.
Do not run simultaneous writers. The original current_snapshot and
current_findings refer to their original snapshot_as_of date. A new clone
starts with no private history. Never force-add the file.

- Inventory includes active pods, standard workload controllers, Rollouts,
  CronJobs, unfinished Jobs, all PVCs and PVs, Longhorn, VolSync, Argo apps
  and retained drills. Join latest_audit.claims by pv to volumes. An empty
  sources list means no direct VolSync source was found. Check alternatives
  such as NAS backups and classify caches before reporting missing protection.
- A missing usage sample is unknown. Cross-check with host MemAvailable and
  the scheduler's allocatable resources. Do not resize a workload using
  one observation. Capacity estimates include pending and terminating pods.
- For storage changes, check engine RW modes, actual node availability and
  scheduled capacity. Recheck after 5–10 minutes of recovery activity.
  Never delete a sole replica. Follow [backup procedures](backups.md) for
  isolated drills and [recovery guidance](../cluster-health-recovery.md)
  before maintenance. Check status even when Argo reports Synced.
- Argo CD applying a Restic cache class does not move existing cache volumes.
  Use [the source cache replacement procedure](backups.md#replace-a-legacy-restic-source-cache)
  to verify placement one source at a time. Preserve application claims and
  repository references; stop if a cache is still in use by Restic.

## Alert history

Check both Grafana organizations at grafana.kleinsorge.dev and
monitoring.kleinsorge.dev. Use authenticated read-only Grafana API calls
to /api/orgs, /api/v1/provisioning/alert-rules, /api/annotations with
type=alert and explicit from/to in epoch milliseconds, and /api/datasources.
Check pagination and record the query boundaries. Never copy credentials
or raw notification bodies into the incident record.

Both instances pointed to the same Prometheus during this shift. Inspect
/api/v1/rules and /api/v1/alerts on that backend. Query ALERTS by alertname
and alertstate for the retained period in bounded intervals. Keep the
first and last observed samples, gaps, and pending versus firing separate.
An absent series after a scrape gap does not establish resolution. Compare
Alertmanager /api/v2/alerts and Loki streams for grafana, alertmanager and
prometheus. Alertmanager holds current notifications, not a complete archive.
Loki uses emptyDir and a seven-day limit. Check the first available timestamp.
Correlate with Git, node boot times and [hardware history](../hardware-and-cluster-issues.md).

## Recovery log, 2026-12-15 UTC

- 01:35. metal0 unreachable. Operator reports a dark front LED, illuminated
  rear Ethernet, no keyboard lights or HDMI and an unsuccessful power drain.
  This corrects the earlier no-lights description. No verified POST. External
  adapter, DC input, switch and board remain possibilities. No evidence
  establishes disk failure. Keep other voters powered. Check the adapter LED
  disconnected and connected. Stop if it goes out. Use a spare only after
  matching the Dell 3080 Micro label and compatibility. Do not move disks.
- 01:38. Installed the existing SMART collector on metal1 via the prerequisites
  template alone. Its timer and exporter reported 28 unsafe shutdowns.
  All three voters subsequently exported counters. All had active hardware
  watchdogs, BIOS 2.35.0 and powersave governor. metal1 has an additional
  unmounted ST500LM034 SATA disk. Its partitions contain an LV. Preserve it.
- 01:43. [PR 268](https://github.com/joekleinsorge/freshlab/pull/268)
  merged as 80c75b7. Prometheus had no accessible replica for its default
  claim. Verified Retain policies, then reconciled only the merged storage
  field while an older sync waited on node-exporter. Prometheus started
  on metal1 with new 32 GiB longhorn-retain storage. Checked the original
  50 GiB claim was still Bound, HTTP readiness and the unsafe shutdown rule.
  New history starts near 01:43:32. The original volume remains faulted.
  Do not revert the template name until the old claim is verified readable.
  Reverting switches the active database and leaves separate histories.
- 01:45. Paperless disposable drill qr6qz passed database and original-file
  checks. Its temporary claim and destination were removed. Immich drill
  hswxz restored and started PostgreSQL, passed schema validation, then
  failed when pg_dump attempted to fsync /dev/null. This does not prove
  the cause of the December 3 failure. [PR 269](https://github.com/joekleinsorge/freshlab/pull/269)
  merged as 63375d0. It streams the complete dump to stdout redirected to
  /dev/null, preserves errors and changes no production database settings.
- 01:48–01:50. Both Grafanas returned zero managed rules and annotations.
  Loki's oldest matching Grafana and Alertmanager logs began December 13
  around 16:48 and 16:52 UTC. Matches were migrations and repeat-interval
  warnings. The old Prometheus history on metal0 was unavailable. Do not
  represent the gap as a clean interval. Review the original database from
  an isolated copy after metal0 recovery if feasible.
- 01:51. Direct gateway request to Kindle Weather with hostname and TLS
  intact returned 200 on .228. Blackbox resolved .227 and failed. Both
  Google and Cloudflare DNS over HTTPS returned .228. LAN DNS also returned
  .227 when queried via port 53. Check the UniFi override and interception
  with an authorized session. Correct only the stale record and verify
  probe_success from the cluster. Leave public records unchanged.

## Remaining work in priority order

1. Keep metal0 out of service. Preserve both stranded volumes. If hardware
   recovery resumes, check POST, root media, kernel, previous boot and
   memory integrity before allowing the node to rejoin.
2. Keep Frigate on `frigate-media-replicated` and retain the detached
   archive. The media claim has no recurring backup by policy; verify two
   independent Longhorn copies after storage recovery. Keep the historical NAS
   repository for [archive restores](backups.md#frigate-recording-backup-policy).
3. Authelia and Frigate config each had two RW copies out of three. metal2
   remains excluded for storage. Recheck the exclusion, link errors, thermal
   trends, free capacity and WAL stalls before changing it. Follow
   scripts/reconcile-storage-policy.py in report mode first. Its readiness
   gate blocks replica increases for RomM while metal0 is down. RomM is
   parked, with a 503 on its route and one assets replica. Confirm the new
   backup and redundancy before restoring availability.
4. Recheck N+1 scheduling after physical recovery. No drain or stress test
   while a node is unavailable. Keep the NAS library and Restic
   data failure domain distinct from app database tests. Verify an
   independent NAS copy and isolated etcd recovery before migration.
5. Record UTC evidence, change commit, rollout status, validation, owner
   and next action here and in the local incident timeline. Compare
   sustained resource and temperature trends before buying hardware.

## Verification and alert changes

At 01:56 UTC, Immich rerun freshlab-restore-drill-zlgqp succeeded after
isolated PostgreSQL startup, schema validation and full logical dump.
Both latest drills passed check-restore-drills.py. Verified cleanup of the
temporary destinations and claims. Immich photos live on separate NFS
storage and were outside the drill.

On the fresh TSDB, extrapolating minutes of growth generated pending
predictions. Require an older sample in the first hour of the six-hour
window. Keep immediate capacity thresholds and restrict PVC forecasts to
kubelet, since the API server repeated the same data in the wrong namespace.
Keep the shared five-minute Kindle Weather alert in place of duplicate
five and ten minute pages. Retain Alertmanager notification data for 192
hours to cover weekly reminders. This is not an archive of alert transitions.
Verify the shared alert, rule evaluation, retention and Alertmanager readiness
after reconciliation. Roll back the alert changes as a unit if coverage
regresses. Keep the replicated claim identity unchanged.

## Deployment verification, 02:27 UTC

[PR 270](https://github.com/joekleinsorge/freshlab/pull/270) merged at
16ae8e5. Argo reconciled Kindle Weather. A node-exporter DaemonSet wait
still held an older monitoring operation. After checking revision, previous
values and server dry run, applied only the two forecast expressions and
notification retention from Git. Both applications reported Synced. Monitoring
health remained Progressing due to metal0. Both forecast rules evaluated
successfully and the shared endpoint alert remained active. During the
Alertmanager restart Prometheus logged three send errors at 02:24:53–58.
Readiness, one active notification endpoint and receipt of current alerts
were subsequently confirmed. Individual email delivery was not verified.

The 01:57 smoke run returned 34 HTTP 200s, an expected protected 401 and
one 503 (RomM). The external result does not clear the cluster-side Kindle
Weather DNS failure. The 23 terminating pods, failed target IPs and blocked
Longhorn disruption budget mapped to metal0. Two retained failed Jobs
were dated Dec 12 (Longhorn trim) and Dec 13 (Plex VAAPI). Their pod logs
had expired. A synthetic three-second VAAPI encode on the live Plex pod
returned 29,892 bytes on stdout at 02:26. This verifies the current encode
path only. Do not delete historical Jobs to clear alerts.

The storage policy dry run requested a second RomM assets replica. No
change made while the node readiness gate fails. Memory requests excluding
metal0 were 25.3 GiB against 23.7 GiB with the 20% reserve. Check again
after physical recovery. The newest etcd archives on all three voters
matched their respective NAS mirrors and passed ZIP CRC checks. The metal1
archive was older (Dec 14 12:17 UTC) than the other two (Dec 15 00:17 UTC).

## Shift checks, 02:29–06:05 UTC

Ownership moved to a new session at 02:29 UTC with this handoff, the skill
and a copy of the ignored incident record. No live cluster or host change
was made during this shift. Every check below was read-only. The Ansible
run used check mode.

- Shift start at 02:29 UTC: API ready, metal1–3 Ready, metal0 NotReady.
  Restore drills passed. Every single-node exclusion failed the 20% memory
  reserve. The smoke test returned 34 HTTP 200s, the expected 401 and the
  RomM 503. Five Argo applications were Progressing because DaemonSets
  wait for metal0. Unhealthy Longhorn volumes: the old Prometheus and
  Frigate restore claims (faulted), and authelia-data and frigate-config
  (degraded, three replicas requested with two eligible nodes).
- Memory: kubectl top put metal2 and metal3 at 104% and 102% of
  allocatable. Allocatable excludes 5 GiB of reservations, so they were not
  out of memory. Pod requests were 7.9–8.2 GiB per voter against 2.4–6.6 GiB
  of pod usage. Prometheus requests 6 GiB and used 0.7 GiB on its new
  database. Its values file records 5 GiB or more on a full database, so
  its request was left unchanged. Do not resize workloads from this window.
- PCIe: metal1's previous boot logged 4,176 `RxErr` events on root port
  `00:1b.0` from Dec 13 17:05 UTC. It also logged NVMe data-link timeouts,
  and its kernel log ended Dec 14 15:19 UTC. metal1 was the only voter
  without `pcie_aspm=off`. The inventory now sets it (HW-006). Check mode
  reported one change: the GRUB drop-in on metal1. metal2 and metal3 were
  unchanged. The unchanged inventory reported no change on metal1. All
  three current boots had 0 `RxErr` at 06:00 UTC.
- etcd: metal1 logged a 2.35 s WAL fdatasync at 03:40 UTC with no `RxErr`
  in its current boot. ASPM alone may not stop these stalls. Compare the
  slow-fsync rate before and after metal1's next boot.
- Temperature: NVMe on metal1 and metal3 crossed the 65°C alert threshold
  several times between 01:54 and 03:20 UTC. They peaked at 73°C and 74°C.
  The ten-minute alert went pending but never fired.
- Clock: metal1 and metal2 read their hardware clocks as 2026-05-25 at
  each of their last two boots. k3s started before NTP corrected the time.
  metal1's k3s logged TLS certificate failures until the correction
  (HW-009).
- Kindle Weather: both LAN resolvers still answered `.227` at 06:00 UTC.
  Nothing serves `.227`, and the gateway at `.228` returned 200 for the same
  name. A port 53 query to a public resolver from the LAN also returned
  `.227`. Earlier DNS-over-HTTPS checks returned `.228`, so the router
  answers port 53 queries itself. external-dns writes only Cloudflare
  records. The fix is the UniFi local record.
- metal2 storage readiness: it had 0 `RxErr` this boot and 4–5 ms mean
  write await over three hours. It had no slow WAL fsync from 01:00 to
  06:00. It froze on Dec 12 without a log trace and logged a 2.4 s fsync on
  Dec 14. Keep it excluded from Longhorn until a full day passes without a
  stall.

### metal1 PCIe ASPM apply, 2026-12-19 UTC

At 01:40, after [PR 272](https://github.com/joekleinsorge/freshlab/pull/272)
merged, ran the tagged playbook from `metal/`:

```sh
make prepare ANSIBLE_LIMIT=metal1 ANSIBLE_EXTRA_ARGS="--tags pcie-aspm"
```

Ansible installed `/etc/default/grub.d/99-freshlab-pcie-aspm.cfg` and
regenerated GRUB on metal1 only, with no failures. At 01:41, a direct check
confirmed the drop-in exists and five Linux boot entries in
`/boot/grub/grub.cfg` contain `pcie_aspm=off`. The boot ID was unchanged
and `/proc/cmdline` still lacked the option. No reboot occurred; the
setting takes effect at the next boot. The API and etcd readiness checks
passed before and after, and all three control-plane nodes stayed Ready.

### Frigate interim media volume full, 2026-12-19 UTC

- Impact: from about 08:40 to 09:12 Frigate dropped camera segments with
  `No space left on device`. frigate-media-interim (40 GiB) read 0 bytes
  free, and FreshlabPersistentVolumeCriticalSpace, LowSpace and WillFill
  fired for it.
- Cause: the back camera reports motion in every segment, so one day of
  motion retention stores close to continuous video. Frigate estimated
  2.1 GB/h for front and 2.6 GB/h for back; recordings measured about
  60 GiB a day, and alert and detection clips kept for five days add about
  5 GiB a day. 40 GiB held about 15 hours. Since Dec 15 the volume stayed at
  5–9 GiB free only through Frigate's emergency cleanup, which deletes the
  oldest hour whatever the alert retention says.
- Stall: from its 17:26 Dec 18 run, the emergency cleanup saw a database
  view frozen at that time. frigate.db was not checkpointed again, its WAL
  reached 485 MB and frigate-config fell from 0.9 to 0.43 GiB free. Once
  the cleanup had deleted every file in that view it cleared 0 MB per run
  (`Could not clear 4724.54 MB`, from 06:51). Between 09:07 and 09:12 the
  view released without a restart: the 09:12 run cleared 4.7 GB, the
  database checkpointed and recording resumed. Neither the freeze nor its
  release has an established cause.
- Change: the interim claim is sized at 110 GiB, and the configuration
  regression check now fails when the media claim cannot hold the
  configured retention with 25% free. Longhorn grows the volume online;
  nothing is deleted. The restore claim, its replica and its paused backup
  are untouched. The expansion takes metal1's scheduled Longhorn storage
  from 339 to 409 of 437 GiB.
- After reconciliation: expect WillFill for about a day while recordings
  grow towards 60 GiB, then roughly 75–80 GiB used. Kubernetes rejects
  shrinking a claim, so do not revert the size; the claim is deleted when
  Frigate returns to the restore claim.

The Helm values use the Frigate 0.18 recording schema: no continuous
retention, one day of motion recordings, and five days each for alert and
detection recordings in motion mode. Frigate's migration ignored the old
per-object recording overrides; the separate per-object snapshot retention
is unchanged. The 110 GiB interim claim still fits the recording policy.
A change to the recording configuration restarts Frigate once. After Argo CD
reconciles it, check the effective retention and confirm new segments land.

### Cluster smoke test failure, 2026-12-19 UTC

Every scheduled smoke run since Dec 13 fails at "Wait for the tested Git
revision to reconcile". The watchdog fails because it reads that result.
The 08:01 run timed out after 15 minutes on five applications. alloy,
istio-system, kube-prometheus-stack, node-problem-detector and
smartctl-exporter stay Progressing because their DaemonSets still count
metal0. The kube-prometheus-stack automated sync that started on Dec 14 is
still Running, waiting on the node-exporter DaemonSet. At the time, the offline
worker was still a scheduling target. Removing that record clears the DaemonSet
blockage without relaxing the revision gate.

A read-only local run of `scripts/cluster-smoke-test` at 08:38 showed what the
gate hides. Six failures are already known: metal0 readiness and pressure,
the five applications, eight DaemonSets at 3 of 4, four Longhorn volumes,
the Frigate restore claim and RomM replica policy, and the parked RomM 503.

One failure was new. Since about 02:30 the LAN resolver answers `.228` for
every `*.kleinsorge.dev` name. That change fixed Kindle Weather: its cluster
`probe_success` returned to 1 at 02:32. On the runner host metal3, `argocd`,
`argocd-mcp` and `workflows` all resolved to `.228` and returned 404. The
same requests pinned to `.230` and `.229` returned 200, 401 and 200.
Blackbox `probe_success` for Argo CD and Workflows dropped to 0 at 02:37,
and `FreshlabApplicationEndpointDown` fired for both. A workstation with
`/etc/hosts` entries for argocd and workflows still showed 200, which hid
the problem there.

Change: `system/argocd/templates/lan-routes.yaml` attaches the three hosts to
the shared gateway as well. ExternalDNS skips those routes. The render
differs only by the three HTTPRoutes. A server dry run accepted them.
`test/health/config_test.rb` fails if a dedicated Argo host loses its
shared-gateway route or its DNS exclusion.

Rollback: revert the change. The dedicated gateways and public records are
unchanged, so only LAN clients lose these three hosts again.

### Frigate config claim filling, 2026-12-19 UTC

- Impact: at 13:50 frigate-config had 332 MiB of 974 MiB free and lost about
  31 MiB an hour, so it would have filled around midnight. Frigate cannot
  write its database on a full config disk. FreshlabPersistentVolumeWillFill
  had fired for it since 21:42 on Dec 18.
- Cause: `frigate.db-wal` reached 595 MB. Frigate's main process held a
  shared lock on WAL read mark 1 in `frigate.db-shm` (byte 124 in
  `/proc/locks`) in every sample, so no checkpoint could reset the WAL.
  `frigate.db` was last written at 09:12. Free space had fallen steadily since
  17:41 on Dec 18, close to when the emergency cleanup's view froze in the
  media incident above. Which thread holds the transaction is not established.
- Front camera: from 08:40 the front watchdog restarted its record ffmpeg
  every 90 seconds, 200 times in five hours. While the media disk was full,
  the move of `front@20261219085558+0000.mp4` from `/tmp/cache` failed and
  left an empty `recordings/2026-12-19/08/front/55.58.mp4`. Frigate 0.18.4
  skips a segment whose destination exists without deleting its cache file.
  It then republishes that 08:55 segment as the camera's latest valid
  segment, which the watchdog reads as stale. Motion segments were still
  saved, with a short gap at each restart. The back camera was unaffected.
- Change: a pod annotation, `freshlab.kleinsorge.dev/restart`, restarts
  Frigate through Argo CD. The restart drops the read transaction and the
  tmpfs cache. The config claim grows from 1 to 2 GiB online, so a recurring
  stall gives about two days between the alert and a full disk. Claims cannot
  shrink. The growth adds 1 GiB to the replicas on metal1 and metal3. Nothing
  is deleted, and the media claims and their backups are untouched.
- After reconciliation: expect a minute or two without recording while the
  pod is replaced. Within about two minutes of start, Frigate's cleanup
  truncates the WAL once it exceeds 10 MB. The empty 08:55 file has no
  database row and stays on the media disk.

Rollback: revert the change. Reverting the annotation restarts Frigate once
more. Keep the claim at 2Gi, because Kubernetes rejects a smaller request.

### Next bounded actions

1. After Argo CD applies `lan-routes.yaml`, check from metal3 that
   `https://argocd.kleinsorge.dev/` and `https://workflows.kleinsorge.dev/`
   return 200, and that `https://argocd-mcp.kleinsorge.dev/mcp` returns 401.
   Also check that both blackbox probes return to 1.
2. At metal1's next boot, confirm `pcie_aspm=off` in `/proc/cmdline`, node
   readiness, the watchdog and Longhorn rebuilds. Do not reboot solely for
   this change. Hold planned power work until the [capacity, quorum and
   storage gates](../adr/0002-stage-control-plane-memory-upgrades.md#installation-gates-and-acceptance)
   pass. Do not treat skipping the drain as a way around a failed gate.
3. After the Frigate restart reconciles, confirm frigate-config reads 2 GiB
   in the claim and in `df` inside the pod, `frigate.db-wal` is under 10 MB,
   no process holds read mark 1 for long, and the front watchdog is quiet.
   After a day, confirm the interim media claim stays above 25% free and the
   WAL stays small. If the WAL grows again, find the thread holding the
   transaction before restarting.
4. Treat metal0 as out of service. Do not wait for hardware recovery to
   verify the surviving cluster.

Rollback: set `disable_pcie_aspm` back to false for metal1, rerun the same
`make prepare` command and boot once. The removal task deletes the drop-in
and regenerates GRUB.

### Three-node operation, 2026-12-20 UTC

- The API and all three etcd voters were healthy. The offline worker still
  counted toward eight DaemonSets and blocked the scheduled revision check.
  At 23:39 UTC, removed only the Kubernetes Node after verifying its lease,
  role, pod placement and lack of attached volumes. The worker's failed power-on
  attempt was the basis for treating it as offline. Do not reconnect it or
  schedule on it until it passes the hardware and storage rejoin checks.
- Both historical claims remain Bound and detached. Their stopped Longhorn
  replicas still reference the original disk. Do not remove the Longhorn node
  or either replica. The Frigate archive PV uses the `Delete` reclaim policy,
  so deleting its PVC is not safe. The active Prometheus and Frigate claims
  were unchanged.
- RomM had a current off-node backup but one assets replica. Metal3 had room
  above the storage floor; the second copy reached healthy on that node at
  23:40 UTC. Keep the two-replica requirement and verify the live route before
  declaring RomM available. Metal2's Longhorn exclusion is unchanged.
- Check the tested Git revision, all published routes and the next scheduled
  smoke and watchdog runs. Refresh the surviving host health timer's copy of
  the code and policy as documented in [Testing](testing.md#checks-outside-kubernetes).
  Do not revert by recreating a stale Kubernetes Node. If RomM causes pressure,
  scale its two Deployments back to zero in Git and retain the rebuilt replica.

### metal2 Longhorn scheduling, 2026-12-21 UTC

- The 24 hours ending at 05:22 had no PCIe `RxErr` or etcd `slow fdatasync`
  in the retained metal2 journals. The boot ID did not change. Prometheus had
  1,440 samples of `freshlab_etcd_slow_wal_fsync_events`, all zero. That
  collector reports WAL fdatasyncs above etcd's one-second threshold; the
  native `etcd_disk_wal_fsync_duration_seconds` histogram was not available
  in Prometheus. NVMe temperature peaked at 62 °C.
- All three etcd voters were Ready. metal2 had 391 GB available to the host
  filesystem and no scheduled Longhorn replicas. Its existing disk already
  allowed scheduling, but the Longhorn Node disabled it and requested
  eviction. `authelia-data` and `frigate-config` each had three `RW` replicas:
  two on metal1 and one on metal3. Longhorn reported both volumes healthy,
  but neither had a third failure domain.
- Git restores node-level scheduling and clears eviction without changing
  the existing disk spec, PVCs, replica counts, or backup configuration.
  The Node is protected from Argo CD pruning and application deletion.
  Existing best-effort auto-balance can place a replica on metal2 for each
  volume, with one concurrent rebuild per node. Longhorn retires surplus
  copies after replacements become healthy; do not remove replicas by hand.
- Recheck the clean window before rollout. During recovery and at least
  10 minutes after it, check etcd readiness, slow WAL fsyncs, kernel RxErr,
  NVMe temperature and Longhorn volume and engine state. Expect one `RW`
  replica per voter for both volumes and no ongoing rebuilds. Run the
  cluster smoke test after Argo CD reaches the merged revision.
- If a stall or RxErr returns, if quorum or serving degrades, or if NVMe
  exceeds 65 °C for 10 minutes, set `storageNodes.metal2.allowScheduling`
  to `false` in Git and keep `evictionRequested: false` to retain any
  rebuilt copies. Do not remove the declaration as a rollback; prune
  protection leaves the live flags in place. Disabling scheduling does
  not cancel an in-flight rebuild; assess its progress and spare replicas
  before any emergency intervention.

### Staged memory capacity, 2026-12-21 UTC

- All three voters were Ready and etcd was ready. The live check still
  failed each voter loss at 23.3 GiB requested against 15.8 GiB with the
  20% reserve. CPU passed at 9.83 against 11.20 cores.
- The [selected two-kit stage](../adr/0002-stage-control-plane-memory-upgrades.md)
  projects at least 28.6 GiB after any single voter loss. The captured load
  fits; the observed 30.4 GiB transition peak does not. Peak validation is
  still open. No resource requests or reservations changed.
- Next: confirm compatible kits and qualify capacity and storage placement
  for the first installation. Hold voter power work until the preflight
  passes. No purchase, shutdown, or installation has been made for this stage.

### First memory install window, 2026-12-22 UTC

- All three voters were Ready and etcd was ready. The live check failed each
  voter loss at 26.3 GiB requested against 15.8 GiB, including a Pending
  3 GiB Plex backup mover. CPU also failed at 11.76 against 11.20 cores.
  Two Longhorn v1.13.0 instance managers, one on metal2 and one on metal3,
  still hosted eight running engines after the move to v1.13.1. Each requests
  0.84 cores. They leave when those volumes restart on the new managers.
- A week of Prometheus data shows that trimming requests cannot close the
  gap. Each workload's weekly peak working set sums to 17.7 GiB, above the
  15.8 GiB budget.
- Even with every household app paused, metal1 and metal3 cannot carry
  metal2's load at the 20% reserve. The operator approved
  [the first-install plan](../adr/0002-stage-control-plane-memory-upgrades.md#installation-gates-and-acceptance):
  install on metal2 first, then metal3. For the metal2 install only, pause
  the household apps except Frigate, MQTT and the Intel GPU plugin, and
  suspend scheduled backups. That leaves 18.3 GiB requested against 19.7 GiB
  allocatable. Actual use at 18:42 projected about 19.8 GiB on the two hosts'
  29.7 GiB.
- Next: buy the two kits. When they are at hand, prepare the pause change,
  a no-eviction drain, and a replenishment hold for the window. The hold
  needs its own approval. No purchase, pause, drain or installation has
  been made.

### Longhorn filesystem trim and snapshot tickets, 2026-12-21 UTC

- The weekly job had no successful runs. Its December 19 logs named three
  engine attachments without a mounted filesystem. Seven snapshot tickets
  on six volumes had no matching Longhorn Snapshot object or engine snapshot.
  Two December 15 snapshots were already marked removed and did not own the
  tickets. Application attachments, including RomM after its return, are
  separate CSI tickets and must not be removed.
- The `freshlab-filesystem-trim` Kubernetes CronJob keeps the Saturday 01:10
  UTC schedule. It looks for a live workload and satisfied CSI attachment,
  verifies that the bound Longhorn PV is a filesystem, and trims serially
  through Longhorn. A mount disappearing before the call is a skip; other
  errors fail the job. The daily Longhorn snapshot cleanup job still handles
  purging; the trim runner does not issue an extra purge.
- Longhorn 1.13.1 fixes a [V1 trim data-loss bug](https://github.com/longhorn/longhorn/issues/14695).
  Updating the manager alone does not update existing engines. Longhorn stages
  eligible engine upgrades at one per node. The trim runner reports a mounted
  volume as blocked until both the running and desired engine are at a fixed
  version and the engine confirms snapshot removal is disabled. A green Job
  with no trimmed volumes is not proof of maintenance.
- `freshlab-snapshot-ticket-cleanup` runs every six hours. It only removes
  generated snapshot tickets that have had a stable status for six hours and
  whose snapshot is missing both in Kubernetes and from a running, stable
  engine. It rechecks both before patching, and tests the attachment resource
  version and the exact ticket values. It never deletes a snapshot, removes
  finalizers, or edits CSI tickets. A snapshot that still exists may be
  retrying; investigate its operation rather than removing its attachment.
- Only the two schedules may start these Jobs. At 19:11 UTC, when Argo CD
  created the shared `freshlab-storage-maintenance` ConfigMap, Reloader
  started an unscheduled trim Job; the engine guard blocked all 22 volumes.
  With `autoReloadAll`, Reloader 1.4 reacts to a ConfigMap being created,
  changed or deleted, and to its own restart. It then starts a Job from each
  CronJob that mounts the ConfigMap. It also deletes and recreates each Job
  that mounts it, scheduled and finished Jobs included, which runs them
  again. The ConfigMap therefore carries `reloader.stakater.com/ignore:
  "true"`, which also covers Jobs created before it. Both CronJobs and their
  Job template carry `reloader.stakater.com/auto: "false"`.
  `test/health/config_test.rb` fails without either. Prove Reloader behaviour
  in an isolated cluster, never by changing the live ConfigMap.
- Both Jobs retry a Kubernetes API answer of 429 up to five times, waiting
  1, 2, 4, 8 and 16 seconds or the server's longer `Retry-After` (at most 30),
  and log each retry with the server's message. Only the controller-manager
  leader's API server builds every resource cache at start. The others build
  the cache for a Longhorn resource on the first request for it and answer
  `429 storage is (re)initializing` until it is full. On 2026-12-22 at 18:45
  UTC that failed a cleanup run, the first to list snapshots through metal1's
  API server since its 10:14 restart. There was no flow-control rejection.
  Expect a retry line after any API server restart. Retries that use up all
  five point at flow control instead, so read
  `apiserver_flowcontrol_rejected_requests_total` in Prometheus. Other errors,
  including 5xx answers and refused connections, still fail the run.
- After reconciliation, confirm all managers use 1.13.1 and the trim
  CronJob has the Freshlab job template and no Longhorn owner reference. The
  old Longhorn RecurringJob of the same name must be absent. Watch etcd and
  volume health while the engines upgrade. Check the cleanup job log, confirm
  the previously orphan-only volumes detached, and confirm active CSI tickets
  and retained snapshots remain. At the next scheduled run, require a Complete
  trim Job with at least one trimmed volume and no blocked or failed volumes.
- Those checks passed between 2026-12-21 and 2026-12-26 UTC. All three
  managers and every running engine use 1.13.1, and Argo CD tracks both
  CronJobs with no owner reference. The 00:45 cleanup on 2026-12-22 removed
  all seven orphan tickets. Both orphan-only volumes detached at 00:46, and no
  snapshot-controller ticket remains. CSI tickets changed only when pods were
  replaced. Retained snapshots changed only through VolSync and Longhorn
  rotation, days before the trim. The 2026-12-26 01:10 run trimmed 24 volumes,
  blocked none and failed none. Longhorn answered 200 to each trim request,
  and every volume kept the same snapshot count across the run.
- To stop either operation in Git, set `storageMaintenance.suspendTrim` or
  `storageMaintenance.suspendTicketCleanup` to `true`. Do not restore the
  previous unguarded trim during rollback. Suspend trim before attempting an
  engine downgrade. Treat any quorum, storage, or serving regression as a
  reason to stop the rollout; do not force-detach volumes or delete replicas.

### Host health timer refresh, 2026-12-21 UTC

- At 02:48, the `host-health-code` tag replaced metal3's copies of
  `scripts/check-cluster-state.py` and
  `docs/operations/reliability-policy.json`. A check-mode run first showed
  that only those two files would change. The installed hashes matched main,
  and the GitHub runner service kept its process, start time and zero
  restarts.
- Before the refresh, every sample failed on the removed worker and the
  historical Frigate restore claim. The 02:51 sample passed.
- In the next 35 hours, 312 of 387 samples passed. Until 10:18 on
  2026-12-22, each failure run lasted seven samples or fewer. They reported
  attached-and-degraded volumes, mostly VolSync source and cache volumes, or
  claims briefly short of two healthy replicas. From 10:18 to 11:28,
  configuration claims including Radarr's, Sonarr's and Prowlarr's were short
  of two healthy replicas.
- From 11:17 on 2026-12-22, every sample fails on a stale Plex
  configuration backup. The 09:07 mover requests 3 GiB of memory, and no
  node has that much memory unrequested, so the pod stays Pending. The timer
  is reporting a real capacity gap; do not change the checker or policy to
  clear it.

### Frigate interim recordings on two copies, 2026-12-22 UTC

- Impact: frigate-media-interim had one Longhorn copy and no backup. Its
  replica count of 1 was set live on Dec 14 and never declared. Losing the
  node holding that copy stops recording, so it failed the storage gate for
  voter power work in [ADR 0002](../adr/0002-stage-control-plane-memory-upgrades.md#installation-gates-and-acceptance).
  No recordings were lost.
- Evidence: the copy moved from metal1 to metal2 between 06:05 and 06:28.
  Longhorn then rebuilt a throwaway copy onto metal1 twice, 06:35–07:55 and
  10:10–11:11, and removed the second as surplus. metal1 went NotReady
  07:52–08:00 and 10:15–10:18 without rebooting. It logged up to about 68
  slow etcd WAL fdatasyncs in 15 minutes, and its NVMe reached 86 °C. The
  [auto-balance rebuild loop](#longhorn-auto-balance-rebuild-loop-2026-12-22-utc)
  entry records the cause of those stalls.
  `freshlab_etcd_slow_wal_fsync_events` counts the last two minutes and is
  collected and scraped each minute, so `sum_over_time` counts each event
  about twice: that 15-minute peak summed to 136. Use `max_over_time` to
  look for stalls and halve a sum to estimate the count.
- Change: Frigate records to a new 110 GiB claim,
  frigate-media-interim-replicated, on the two-copy `longhorn` class.
  Longhorn creates both copies empty, so no bulk rebuild runs. metal3 had
  350 of 437 GiB scheduled, so hard anti-affinity places the copies on
  metal1 and metal2. Its `replica_only_volumes` policy entry requires two
  healthy copies on separate nodes without a backup. The configuration test
  fails when the claim Frigate records to has no such entry. Frigate
  restarts once.
- Data: nothing is deleted. The old claim stays in Git, detached, with its
  copy on metal2. Recordings and clips from before the switch stay listed in
  Frigate's database, but their files are on the old claim, so they do not
  play. Motion recordings age out after a day and alert and detection
  recordings after five days.
- Verified after reconciliation, 14:48–15:54: Argo CD applied the change at
  14:48:54 and reads frigate Synced and Healthy. The new claim's replicas,
  on metal1 and metal2, have been RW and healthy since 14:49:13. Longhorn
  read the volume healthy in every sample of the following hour.
- Frigate mounts the new claim at `/media` and wrote segments for both
  cameras from 14:49:33. By 15:54 it held 517 segments and 1.2 GiB.
- The old claim is detached. Its one replica is stopped on metal2, has no
  failure and still holds 113.5 GiB.
- `scripts/check-cluster-state.py` reported only the stale Plex
  configuration backup. The host health timer refresh is in the next
  section.
- From 14:45 to 15:53, metal1 stayed Ready, as it has been since 10:17:52.
  No voter logged a slow etcd fdatasync, and metal1's NVMe peaked at 58 °C.
- Removed on 2026-12-27, after the five-day retention:
  `apps/frigate/templates/media-interim-pvc.yaml` is deleted, so Argo CD
  prunes frigate-media-interim and its Delete reclaim policy deletes volume
  `pvc-1ba6512b-e8a3-4304-83c0-964304fced53` and its 113.5 GiB copy on
  metal2. Before the removal no pod, Job, attachment or VolSync source named
  the claim; a Frigate pod last used it at 14:49:05 on 2026-12-22.
- `frigate-media-interim-replicated` is a different claim and volume. See
  [its separate retirement](#retire-the-110-gib-frigate-recordings-claim).
- Rollback: none. The old claim's recordings had no backup and are deleted
  with it.

### Retire the 110 GiB Frigate recordings claim

- Frigate switched from `frigate-media-interim-replicated` to the 130 GiB
  `frigate-media-replicated` claim without shortening retention. The
  [throttled copy](../longhorn-rebuild-recovery.md#frigates-copies-stay-off-metal1)
  stopped after four pauses triggered by slow etcd WAL fsyncs. On
  2026-12-27, the final check matched 6,240 listed clips and 1,634 listed
  recordings by path, size and modification time. It found no partial files.
  A copied pre-switch alert played; 10,565 listed recordings
  (35.7 GiB) were left on the old claim. The copy Job and ConfigMap are gone.
- Remove only the detached `frigate-media-interim-replicated` claim from
  the chart. Its PV (`pvc-3dfbae99-ec8c-4800-94b2-49147bd51c1a`) has the
  `Delete` reclaim policy. Argo CD pruning it deletes the Longhorn volume
  and its sole replica on metal2, which accounted for about 99.6 GB of disk
  use before retirement. Leave the active `frigate-media-replicated` claim,
  `frigate-config`, and the detached `frigate-media-restore-20261003` archive
  in place. The archive and its historical NAS repository do not hold the
  uncopied recordings.
- Before merge, verify metal2 has rejoined, Argo CD is reconciling, and the
  old volume is detached with no pod, Job, CSI attachment, or VolSync source
  referencing it. Confirm Frigate mounts the replacement and writes new
  segments. Record the old replica, the active engine's writable replicas,
  and metal2's available and scheduled bytes.
- If the active claim still lacks its second copy, do not prune until that
  copy is healthy or a separate maintenance plan can prevent or safely
  handle an automatic rebuild. The active volume requests two replicas.
  Freeing this disk can clear its scheduling block and trigger a bulk rebuild
  without any manual Longhorn change.
- After reconciliation, verify the Frigate application is Synced and Healthy,
  the old claim, PV, volume and replica are absent, and metal2 reports the
  recovered capacity. Check the active claim is still Bound and recording,
  confirm no unexpected rebuild started, and run the cluster smoke test.
  Verify the required headroom before starting a separate rebuild on metal2.
- Rollback: stop before pruning if a check fails. After pruning, restoring the
  template would create an empty volume, not recover uncopied footage. See
  [ADR 0003](../adr/0003-retire-frigate-interim-recordings.md).

### Host health timer refresh for the two-copy check, 2026-12-22 UTC

- Before the refresh, metal3's copy of the reliability policy did not name
  frigate-media-interim-replicated, so the host timer did not check its
  copies. The hourly smoke check already did, because it runs from a fresh
  checkout of main.
- At 15:11, the `host-health-code` tag replaced metal3's copies of
  `scripts/check-cluster-state.py` and
  `docs/operations/reliability-policy.json`. A check-mode run first showed
  that only those two files would change. The installed hashes matched main,
  and the GitHub runner service kept its process, start time and zero
  restarts.
- A manual run of the installed checker, given a policy copy requiring three
  copies of the claim on standard input, reported the claim below that
  minimum with two independent healthy replicas. `sudo -u freshlab-ops`
  cannot open the caller's `/dev/stdin`, so pass the copy as
  `FRESHLAB_HEALTH_POLICY=<(cat)` inside a shell running as that account;
  nothing is written to the host.
- The 15:15 sample, the first after the refresh, reported only the stale
  Plex configuration backup. The claim then had two healthy RW replicas, on
  metal1 and metal2.

### Longhorn auto-balance rebuild loop, 2026-12-22 UTC

- Impact: from 06:04 to 11:11, Longhorn built and then deleted copies of
  about 20 healthy volumes. Frigate's 113 GiB interim volume was copied onto
  metal1 twice. metal1 went NotReady at 07:51-08:00 and 10:15-10:18 while
  writing those copies. Prometheus and the retained k3s journals were the
  sources; Loki only held data from 10:06.
- Cause: each new copy appeared within a minute of a Longhorn node going
  briefly not ready or unschedulable. Longhorn 1.13.1's auto-balance counts
  only copies on ready, schedulable nodes. It treated the other copies as
  missing and rebuilt them at once, without the 600-second replenishment
  wait. Its 3-minute manager-down tolerance did not apply because the copies
  were already unknown. When the node returned, auto-balance deleted the copy
  on the fuller disk. The rebuild writes caused the next NotReady.
- Stall: during both metal1 rebuilds its P300 held at 77.85 °C. It wrote
  16-50 MB/s at 79-97% busy, with 52-63 ms per write. etcd logged WAL
  fdatasyncs of 1.2-2.1 s. The kubelet's lease updates to the local API
  server timed out, so the node went NotReady. SMART showed no media errors
  and no host thermal-management transitions. metal1 still runs with ASPM L1
  enabled; its configured `pcie_aspm=off` waits for its next boot.
- Git sets `replicaAutoBalance: disabled`. Argo CD updates the
  `longhorn-default-setting` ConfigMap, and Longhorn applies it to the live
  setting without restarting anything. No volume, replica, PVC or backup
  changes. Before the change, no volume had a surplus copy, two copies on
  one node or a rebuild in progress, so nothing waits to be rebalanced. The
  old `frigate-media-restore-20261003` volume keeps its own `best-effort`
  override; it is detached and faulted, so it cannot rebuild.
- After reconciliation, confirm the live setting is `disabled`. Over the
  next day, expect no new copy unless a copy failed and stayed failed for 10
  minutes. For a disposable test volume, remove its metal1 copy, then watch
  metal1's readiness, slow WAL fsyncs and NVMe temperature during the
  rebuild. Stop the test if a voter goes NotReady, metal1 logs more than 20
  slow WAL fsyncs in 15 minutes, or its NVMe reaches 75 °C.
- Remaining risk: a full-size rebuild onto a heatsink-less P300 still heats
  it to about 78 °C and slows its writes. Heatsinks (HW-007), separate
  Longhorn disks (ADR 0001) and activating metal1's ASPM change remain the
  fixes. Rebalancing after a node returns is now manual; follow
  [Longhorn replica rebuild recovery](../longhorn-rebuild-recovery.md#replica-auto-balance-is-disabled).
- Rollback: restore `replicaAutoBalance: best-effort` in Git only with all
  voters stable. The loop returns with the next brief node drop.

### metal1 root and Plex configuration space, 2026-12-24 UTC

- Impact: `FreshlabPersistentVolumeLowSpace` went pending on
  `plex/pms-config-plex-0` (11.7 GiB used of 15 GiB) and
  `FreshlabNodeFilesystemLow` fired on metal1's root (29.4% free of
  466 GiB). Nothing failed; kubelet's eviction line is 15% free.
- Plex: usage grew from about 9.8 GiB on 2026-11-15 to 11.7 GiB, roughly
  0.35 GiB a week, including Plex's own rotating database copies (about
  2.5 GiB). Git grows the existing claim online to 25 GiB, about five months
  above the 25% line. Both replicas are on metal2 and metal3; the growth adds
  10 GiB to each disk's scheduled storage. The StatefulSet claim template
  stays at 15 GiB because templates are immutable; a rebuilt claim must be
  grown the same way before a restore.
- metal1: containerd held 141 GiB in 387 images, 79 used by a container,
  beside 157 GiB of Longhorn replicas on the same filesystem. kubelet only
  collected images above 75% used, while the alert fires at 70%. The k3s
  role now sets `image-gc-high-threshold=65` and `image-gc-low-threshold=55`,
  and `test/health/config_test.rb` fails if the high threshold reaches the
  alert's used line. The change takes effect when k3s restarts. A check-mode
  run of `cluster.yml --tags config` on each voter changed only those two
  lines and restarted k3s; it does not change the k3s version.
- Apply one voter per run, metal1 first:
  `ansible-playbook -i inventories/prod.yml cluster.yml --limit metal1 --tags config`
  from `metal/`. Before the next node, require the node Ready, etcd healthy
  on all three members and no new slow WAL fsync or RxErr. Expect kubelet to
  start deleting unused images within five minutes on metal1 and metal2.
- Frigate: its interim volume `pvc-3dfbae99-ec8c-4800-94b2-49147bd51c1a`
  keeps a 66.6 GiB system snapshot from a replica rebuild at 00:27, marked
  removed. Longhorn cannot purge a snapshot whose child is the live head.
  The head had rewritten 13.8 GiB of its blocks, measured from the replica
  files' data extents on metal1. A filesystem trim discards freed blocks in
  the head and in that removed snapshot, so each replica would drop from
  106.7 GiB to 62-76 GiB. After a trim the snapshot only shrinks, as later
  trims release recordings that retention deletes. Removing it outright
  needs a new snapshot and a coalesce that copies about 40 GiB per replica,
  the kind of write load that stalled metal1 on 2026-12-22.
- Rollback: restore `75`/`60` in the k3s role and rerun the same tag one
  voter at a time. Shrinking the Plex claim is not possible; it stays at
  25 GiB.

### VolSync backup copies stalling metal1, 2026-12-24 UTC

- Impact: metal1 went NodeStatusUnknown at 21:09:50 and was Ready again at
  21:18:18. Longhorn failed all 33 of its replicas at once and rebuilt or
  reused them by 21:38. metal1 also stalled at 09:10, 10:40-10:50, 16:40-16:50
  (Ready=Unknown 16:51-16:53) and 19:49. Sources: Longhorn events, metal1's
  instance-manager log, its k3s journal and Prometheus.
- Cause: each Snapshot-mode backup copied its snapshot into a temporary claim
  on the source's two-replica class. Longhorn wrote the copy to one node, then
  rebuilt the whole copy onto a second. At 21:08:45 that rebuild of Plex's
  15 GiB copy landed on metal1: 594 s at 23-36 MB/s and 92-97% busy, against
  82 s on metal3 for the same file. etcd's WAL shares that NVMe, so etcd and
  the local API server stalled and the kubelet lost its lease. The earlier
  stalls match Plex (09:07) and Jellyfin config (10:47, 16:47) copies onto
  metal1, and hermes-data's 10 GiB copy at 19:48.
- Git switches `plex/pms-config-plex-0` and `jellyfin/jellyfin-config` to
  `copyMethod: Direct`, with a required podAffinity that keeps each mover on
  its app's node, as for `frigate-media`. Every other volsync-system source
  stays on Snapshot, but its temporary claim now uses `longhorn-volsync-clone`
  (one replica, reclaim `Delete`), so nothing rebuilds a second copy. No
  source claim, repository or retention changes; restic keeps each
  repository's history and still uploads only changed data. Both live
  claims' root directories already match the movers' fsGroup with the setgid
  bit, so the kubelet does not relabel them.
- Plex's scheduled "Backup database" task is on (defaults in
  `Preferences.xml`); dated copies exist for Dec 15, 18, 21 and 24. Jellyfin
  has no equivalent. The restore drill for both is described in
  [backups](backups.md#plex-and-jellyfin-drill-manual).
- Verified after reconciliation, 22:12–22:58: Argo CD applied the change at
  22:12:15, created `longhorn-volsync-clone` and reads volsync-system Synced
  and Healthy.
- `qbittorrent-config` (22:17) and `autobrr-config` (22:32) ran on Snapshot.
  Each `volsync-*-src` claim used `longhorn-volsync-clone` with one replica,
  on metal2 and metal3. Longhorn logged no rebuild event. Each run succeeded
  in about 90 s, and the class deleted the copy.
- `jellyfin-config` (22:47) ran Direct. The mover ran on metal2 beside
  Jellyfin, and VolSync created no snapshot or `-src` claim. Restic read
  5.2 GiB in 40 s; the run took 55 s, against about 13.5 minutes for the
  16:47 Snapshot run. Jellyfin did not restart.
- metal1 stayed Ready, as it has been since 21:18:18. Its NVMe peaked at 20%
  busy and 1.9 MB/s of writes, against 97% busy and 35 MB/s during the
  21:00–21:20 stall.
- Plex's first Direct run is at 03:07. The
  [restore drill](#plex-and-jellyfin-restore-drill-2026-12-26-utc) waited
  for it.
- Remaining risk: a single temporary copy, a Longhorn rebuild or Prometheus's
  odd-hour compaction can still write gigabytes onto metal1. hermes-data
  (10 GiB) is the next candidate for Direct. Replacing metal1's NVMe and
  separating Longhorn from etcd (ADR 0001) remain the fix. A Direct mover that
  does not fit beside its app stays Pending, and the backup goes stale.
- Rollback: restore `copyMethod: Snapshot` for the two sources and remove
  `backups.storageClassName`; Argo CD then removes the class.

### VolSync backup copies placed on metal1, 2026-12-25 UTC

- Impact: the one-replica `longhorn-volsync-clone` copies landed on metal1
  again. The 01:07 `frigate-config` and 01:47 `hermes-data` copies pushed slow
  etcd requests to 300-480 a minute on all three voters for about two minutes
  each, and five empty restore-drill claims did the same at 01:12-01:13. The
  03:17 `sonarr-config` copy also went to metal1 and pushed metal1, metal2 and
  metal3 to 183, 149 and 205 slow requests in its first minute. Copies run
  every 15 minutes. Source: each voter's k3s journal ("apply request took too
  long").
- Cause: Longhorn 1.13.1 ranks the disks that pass its scheduling checks by
  usable space (available minus reserved minus scheduled) and places a new
  replica on the most balanced result. At 03:19 metal1 had 178 GiB usable;
  metal2 and metal3 were over-scheduled at -186 and -298 GiB, so every new
  single copy went to metal1.
- Git tags the metal2 and metal3 Longhorn nodes `volsync-copy` and makes
  `longhorn-volsync-clone` require it (`backups.cloneNodeSelector`), so new
  copies and drill claims on that class can only use those two disks. Both
  nodes keep the live `frigate-copy` tag Frigate's recordings volume selects,
  because Argo CD applies a node's tag list whole. Existing volumes, claims and
  repositories do not change; Argo CD recreates the class, which does not
  touch volumes made from it.
- Fit, at 03:19 with over-provisioning at 120%: metal2 had 177 GiB of
  scheduling room and metal3 33 GiB. Every Snapshot source fits metal2; all
  but the 50 GiB `immich-postgres-data-v18` and `paperless-data` copies also
  fit metal3. A copy that fits neither stays unscheduled and its backup waits.
  At 100% over-provisioning only metal2 would take copies, with 90 GiB room.
- After reconciliation, confirm each new `volsync-*-src` volume's replica is
  on metal2 or metal3 and slow etcd requests stay low during the copy.
- Verified after reconciliation, 14:41-15:34: Argo CD recreated the class
  with the selector at 14:41:00 and tagged metal2 and metal3 by 14:41:36,
  with `frigate-copy` kept; longhorn-manager did not restart and no Longhorn
  setting changed. The next four copies each got their one replica off
  metal1: `romm-config-recovery-pvc` at 14:47 on metal3, then
  `radarr-config` (15:02), `sonarr-config` (15:17) and `prowlarr-config`
  (15:32) on metal2. Each read healthy and was deleted within three minutes.
  Slow etcd requests stayed at 34 a minute or less on every voter during
  them, except 69 on metal2 for the one minute of the radarr copy, and every
  node stayed Ready. The 14:47 `openfi-data` copy, still on its two-replica
  class, placed replicas on metal1 and metal2; metal2 logged 108-210 slow
  requests a minute during it.
- Copies on metal2 and metal3 were quiet before: the 22:17 and 22:32
  (2026-12-24) copies on those nodes left them at 0-32 slow etcd requests a
  minute. The largest Snapshot copy holds about 4 GiB of data.
- Remaining risk: copies now write to metal2 and metal3, which also hold etcd,
  and their room shrinks as their volumes grow. A sustained 77 GiB rebuild
  onto metal3 at about 100 MB/s did push metal3 to 540-570 slow requests a
  minute at 03:19-03:21, so a copy that overlaps a large rebuild there adds
  to that load. `openfi-data`'s source still copies onto its two-replica
  class. Replacing metal1's NVMe (ADR 0001) remains the fix.
- Rollback: remove `backups.cloneNodeSelector` and the `volsync-copy` tags;
  Argo CD recreates the class without a selector.

### Plex backup mover memory, 2026-12-25 UTC

- Impact: Plex configuration's last backup finished at 21:24 on 2026-12-24.
  The 03:07 run's mover stayed Pending, and the host health timer on metal3
  reports `plex/pms-config-plex-0` as stale.
- Cause: a Direct mover is pinned to Plex's node. VolSync set the mover
  Job's node selector to metal1, where the claim is attached, and the
  required podAffinity names the same node. plex-0 runs on metal1, which
  had 1952Mi of its 10100Mi allocatable unrequested; the mover requested
  2Gi. metal2 had 326Mi and metal3 2074Mi unrequested. Removing the
  podAffinity would not move the mover off metal1.
- Evidence: Prometheus holds 18 Plex mover runs from 2026-12-19 01:38 to
  2026-12-24 21:19, on metal1, metal2 and metal3. Their peak container
  working set was 127-295 MiB. metal1's MemAvailable stayed above 3.29 GiB
  over the previous three days and read 4.99 GiB at 14:40.
- Git lowers the mover's memory request from 2Gi to 512Mi and keeps the 6Gi
  limit, so Restic's 14-day prune and a cold cache can still use more. The
  last prune was 2026-12-11 15:14, so the next run after 2026-12-25 15:14
  also prunes; no prune has been measured since metrics began. When the
  mover uses more than its request, the kubelet evicts it before Plex under
  node memory pressure: it runs at priority 0, below Plex's
  `freshlab-media-critical`. No claim, repository, schedule, copy method or
  Longhorn setting changes.
- Disk: the mover on metal1 reads Plex's claim from its replicas on metal2
  and metal3 and writes its cache to a replica on metal3, so it adds no
  Longhorn writes to metal1's NVMe.
- Verified after reconciliation, 14:52-15:20: Argo CD applied the change
  at 14:52:45 and VolSync replaced the Pending Job at once; the new mover
  was scheduled on metal1 beside plex-0. It could not attach its cache
  volume for about 22 minutes: Longhorn's offline replica rebuilding held
  that degraded one-replica volume attached on metal3 while the rebuild
  limit is 0. At 15:15:46, once the 14-day prune came due, VolSync
  recreated the Job; the cache volume then detached from metal3 and
  attached to metal1 at 15:16:45.
- The run succeeded at 15:19:11: restic saved snapshot `efa238a0` (62,671
  files, 11.4 GiB processed, 37.9 MiB stored) and pruned the repository.
  Its peak working set was 383 MiB, under the 512Mi request, and metal1's
  MemAvailable stayed above 4.66 GiB. Slow etcd applies peaked at 22 a
  minute on metal1, 15 on metal2 and 4 on metal3 during the run, which
  overlapped `sonarr-config`'s 15:17 Snapshot backup; all three voters
  stayed Ready.
- The 15:20:23 host health sample no longer lists `plex/pms-config-plex-0`.
  It still fails on degraded and one-replica volumes, including this
  mover's cache, and on two snapshots with no engine record.
- After each run Longhorn's offline rebuilding re-attaches the degraded
  cache volume, now to metal1. A later run on another node can wait for
  it the same way until the cache has a second replica.
- Rollback: restore the 2Gi request. The mover then waits for metal1 to have
  2Gi unrequested, as before.

### Plex and Jellyfin restore drill, 2026-12-26 UTC

- Purpose: show that the Direct backups of `jellyfin/jellyfin-config` and
  `plex/pms-config-plex-0` restore to usable databases, following the
  [backups](backups.md#plex-and-jellyfin-drill-manual) drill. Both passed.
- Jellyfin, 00:23-00:27: restored snapshot `3491dc79`, the 22:47 backup of
  2026-12-25, into `jellyfin-config-drill-20261226` on
  `longhorn-volsync-clone`. Its one replica was on metal2. Restic restored
  69,020 files and directories (5.2 GiB) in 2:46. `data/jellyfin.db`
  (243 MB, empty WAL) passed `PRAGMA integrity_check` and holds 51,545
  library items. `data/SQLiteBackups` is empty.
- Plex, 00:28-00:34: restored snapshot `51ce27ee`, the 21:07 backup of
  2026-12-25, into `pms-config-drill-20261226`. Its one replica was on
  metal3 and the mover ran on metal2. Restic restored 123,090 files and
  directories (11.4 GiB) in 3:50. `com.plexapp.plugins.library.db` and
  `com.plexapp.plugins.library.blobs.db`, each with its WAL, passed
  `PRAGMA integrity_check` with Plex SQLite from Plex's image, and so did
  the 2026-12-24 dated copies. The library holds 24,648 metadata items; the
  newest was added at 04:35 on 2026-12-24.
- Each check pod mounted only its restored claim, read-only, with no API
  token. A temporary NetworkPolicy denied all its traffic. It checked
  copies of each database and its WAL in scratch space, so the restored
  claim stayed unchanged.
- Load, from Prometheus: metal1's etcd logged no slow WAL fsync during
  either drill. metal2 logged up to 11 in two minutes while Jellyfin
  restored onto it, and its NVMe rose from 51 to 60 °C. metal3 logged none
  and rose from 46 to 58 °C during Plex's restore and check. All three
  voters stayed Ready.
  The drill would have stopped at 20 slow fsyncs or 70 °C on two readings
  in a row.
- Cleanup: after each check the workflow, `ReplicationDestination`, check
  pod, network policy and claim were deleted, and the PV and Longhorn volume
  were gone within 10 s. Jellyfin and Plex kept running; their live claims
  and backup schedules did not change.
- Found: each restore's `ReplicationDestination` makes a 1 GiB restic cache
  claim on the default two-replica `longhorn` class. Plex's cache put one
  replica on metal1; restic writes little to it, and metal1 stayed quiet.
  The monthly Paperless and Immich drills restore 50 GiB claims onto the
  same two-replica class, which can also place a replica on metal1. Both now
  use `longhorn-volsync-clone`; see
  [Restore drill claims and caches off metal1](#restore-drill-claims-and-caches-off-metal1-2026-12-26-utc).
- Rerun the drill after a storage, backup or database change to either app.

### Restore drill claims and caches off metal1, 2026-12-26 UTC

- Risk: the monthly Paperless and Immich drills (14:17 America/New_York on
  days 2 and 3; next run 2027-01-02 19:17 UTC) restored into 50 GiB claims on
  the default two-replica `longhorn` class, and every restore's
  `ReplicationDestination` made its 1 GiB restic cache on that class too.
  Longhorn 1.13.1 ranks metal1's disk first by usable space, so either claim
  could get a replica there. Five empty drill claims on metal1 pushed slow
  etcd requests to 300-480 a minute on every voter on 2026-12-25, and the
  Plex drill's cache got a metal1 replica (`pvc-85c53e62`) on 2026-12-26.
- Cause of the cache's class: VolSync v0.17.0 builds the cache claim from the
  `ReplicationDestination`'s own volume options, not from `destinationPVC`.
  With neither `storageClassName` nor `cacheStorageClassName` set, the cache
  uses the cluster default class.
- Git: `disposableStorageClassName` in `system/argo-workflows-ops`, set to
  `longhorn-volsync-clone`, is now the drills' claim class and the
  `cacheStorageClassName` of the drills and of `freshlab-volsync-restore`.
  `make restore` still restores into `longhorn` unless `storage-class` says
  otherwise; only its cache moves. `test/health/manifest_test.rb` fails if a
  drill claim or restore cache names another class. No existing claim,
  volume, repository or schedule changes; the next drill is the first to use
  the class.
- Fit, at 00:53 with over-provisioning at 120%: metal2 had 178 GiB and
  metal3 143 GiB of scheduling room, so either takes one 50 GiB drill claim
  and its cache. The drills run on different days under one mutex, so only
  one drill claim exists at a time, and no backup copy starts at 19:17 UTC.
  The latest backups held about 50 MiB for Paperless (168 files) and
  1.9 GiB for Immich's database, so a drill writes little. A claim that fits
  neither node stays unscheduled and the drill fails at its 90-minute
  deadline instead of writing to metal1.
- A server dry run as the drill's service account admitted both drills'
  claims on `longhorn-volsync-clone` and their `ReplicationDestination`s with
  `cacheStorageClassName`, and created nothing.
- After reconciliation, confirm both CronWorkflows name
  `longhorn-volsync-clone` in `create-empty-pvc` and set
  `cacheStorageClassName` in `restore-backup`. During the 2027-01-02 19:17 UTC
  Paperless run, read the Longhorn replicas of the drill claim and of
  `volsync-dst-<workflow>-cache`: each should have one replica, on metal2 or
  metal3. Watch slow etcd requests during it, and do the same for Immich on
  2027-01-03.
- Rollback: set `disposableStorageClassName` back to `longhorn`; the next drill
  then uses the two-replica class again.

### metal1 drive stall and rebuild cascade, 2026-12-24 UTC

- Impact: etcd on metal1 logged slow requests from about 23:00, and more each
  minute from 23:14. metal1 went NodeStatusUnknown at 23:25 and again from
  about 23:27 to 23:35. At 23:32:26 the taint manager evicted 59 metal1 pods,
  including Longhorn's instance manager. All 44 metal1 replicas and the
  engines attached there stopped at 23:33:49, and pods using those engines
  logged I/O errors. metal2 went NotReady at 23:44:07, its instance manager
  was evicted at 23:49, and Frigate's interim volume
  `pvc-3dfbae99-ec8c-4800-94b2-49147bd51c1a` faulted at 23:49:22 because its
  only good copy was on metal2. k3s exited with `leaderelection lost` on
  metal2 at 23:34:36 and on metal3 at 23:48:28, and systemd restarted it.
  Prometheus was down from about 23:45 to 00:58. At 23:51 all three nodes were Ready,
  Longhorn had salvaged Frigate from its metal2 copy, and 42 volumes were
  degraded. Sources: kernel and k3s journals, Kubernetes events, Longhorn
  manager logs and Prometheus up to 23:41.
- Cause: no copy, rebuild or backup started this stall. From 22:20 to 23:23
  metal1 wrote about 70 times and 2 MB a second, as before; the instance
  manager, mostly Frigate's recordings, was its largest writer. Its P300's
  flush time rose from 0.3-1.4 ms to 5 ms at 23:02 and to 10-45 ms by 23:24.
  Its temperature rose from 56-58 °C to 65-68 °C without more load. At
  23:24:49 the kernel aborted 11 NVMe writes that had waited 30 s. Those are
  the first NVMe timeouts in the journal retained since 06:25. SMART still
  shows no media errors, no error-log entries and no critical warning. The
  drive now stops completing writes at normal load, not only under the
  multi-GiB copies that caused the 21:00 stall.
- Spread: Longhorn creates instance-manager pods itself, so they carry the
  default 300 s `unreachable` toleration that DaemonSet pods do not. metal1
  stayed unreachable past it, so the taint manager deleted the pod.
  Prometheus' volume had been degraded for longer than the 600 s replenishment
  wait while metal1's instance manager was being replaced (23:33:28-23:34:48).
  Longhorn found no reusable copy and built a new 22 GiB copy on metal2 from
  23:34:51. metal2's P300 ran 96-97% busy at 31-37 MB/s with 114 ms writes,
  etcd there logged 300-750 slow requests a minute, and its kubelet last
  renewed its lease at 23:43:16.
- etcd leadership: metal2 led etcd until 23:34:40, just after its k3s exited,
  metal3 until 23:47:24, and metal1 since then. While metal1 leads, a stall on
  its drive delays every write until the other two elect a new leader.
- Recovery: by 00:02 on 2026-12-25, 26 attached volumes were still degraded,
  23 of them with their only good copy on metal3. Small rebuilds were landing
  on metal1 and metal2 one at a time. The large ones queued for metal1 were
  Prometheus (22 GiB), Jellyfin config (6 GiB) and Frigate's second copy (72
  GiB). Slow etcd requests jumped to 60-150 a minute on all three voters at
  00:00-00:01 and then fell below 5 a minute on metal1 and metal3, while
  metal2 stayed at 18-57.
- Second round: metal2 went NotReady again from 00:39:32 to 00:40:02.
  Frigate's metal1 copy, failed since 23:49:22, had not been rebuilt yet; at
  00:45:48 Longhorn began rebuilding it from metal2's copy. Within a minute
  metal1's P300 ran 97% busy at 78 °C, writing 10.7 MB/s with 80 ms waits, and
  all three voters logged 300-800 slow etcd requests a minute. A single
  Frigate rebuild was enough to bring back the stall.
- Live changes, 2026-12-25:
  - 00:55: `concurrent-replica-rebuild-per-node-limit` set from 1 to 0, so no
    new rebuild starts. Git keeps 1.
  - 00:57: deleted Frigate's rebuilding metal1 copy
    (`pvc-3dfbae99-…-r-5e596167`, write-only mode). The volume kept serving
    from its metal2 copy. A minute later metal1 was 12% busy at 61 °C, and by
    00:58 metal1 and metal3 logged no slow etcd requests.
  - 00:58: `storage-over-provisioning-percentage` from 100 to 120, the
    `frigate-copy` tag on the metal2 and metal3 Longhorn nodes, and
    `nodeSelector: [frigate-copy]` on Frigate's Longhorn volume. Git now
    carries the setting and the tags (`system/longhorn/values.yaml`); the
    volume's selector exists only on the live volume.
  - 01:19: Prometheus's volume `pvc-3f9b9ef0-9a78-4360-8123-c7f71bcac3c1` set
    from two replicas to one, on metal3. Resuming would otherwise have rebuilt
    its 22 GiB second copy onto metal1. Its failed metal1 copy was left in
    place. Metrics history now depends on metal3's drive alone, and Prometheus
    stops if metal3 is NotReady for five minutes.
  - 03:09: rebuild limit set back to 1 without a 30-minute quiet window (see
    below). Longhorn first coalesced snapshots on metal2's copy, then began
    Frigate's second copy on metal3. A watcher checked every 30 seconds and
    would have deleted the rebuilding metal3 copy and set the limit back to 0
    if a voter went NotReady or any voter logged over 100 slow etcd requests a
    minute for five minutes in a row.
  - 03:22: the stop rule fired. The copy had reached 31% (about 24 GiB) in
    four minutes at about 100 MB/s, then slowed by half while metal3's drive
    heated from 57 to 78 °C. etcd on metal3 logged 205, 221, 542, 569 and 287
    slow requests a minute from 03:17 to 03:21; metal1 and metal2 were back
    under 10 from 03:19, after the 03:17 backup copy. The watcher deleted the
    metal3 copy at 43% and set the limit back to 0. metal3 logged 14 slow
    requests at 03:23 and almost none after, and every node stayed Ready.
    Frigate is back on its single metal2 copy.
  - 14:30: Frigate's volume set from two replicas to one, on metal2, until
    metal1's drive is replaced. Its only copy stayed; nothing was deleted.
  - 15:38: rebuild limit set back to 1 to rebuild the 33 small volumes below,
    under the same stop rule, which now covered whichever copy was
    rebuilding. Longhorn placed all 33 new copies on metal1 and finished at
    16:01. metal1's etcd logged over 100 slow requests in seven minutes,
    peaking at 250 and never more than three minutes in a row; metal2 and
    metal3 stayed under 60. Every node stayed Ready and no k3s restarted. The
    limit stays at 1, as in Git.
  - Not changed: node scheduling and k3s. The k3s restarts that apply the
    merged image thresholds stay on hold until metal1 is quiet.
- Quiet window: until 14:41, every VolSync backup copy landed on metal1 and
  pushed slow etcd requests to 220-480 a minute on all three voters for about
  two minutes: frigate-config at 01:07, five restore-drill claims at
  01:12-01:13 and hermes-data at 01:47. Copies ran every 15 minutes until
  04:32, and metal2 also logged 42 and 45 slow requests in minutes with no copy
  running, so 30 quiet minutes were not reachable before about 05:03. Each
  spike ended within three minutes and every node stayed Ready, so rebuilds
  resumed after the 02:02 copies finished, under the stop rule above. Since
  14:41 the copies require the `volsync-copy` tag and go to metal2 and metal3
  (see [VolSync backup copies placed on
  metal1](#volsync-backup-copies-placed-on-metal1-2026-12-25-utc)).
- Overnight, with rebuilds paused: the 06:02 backup copy on metal1 stalled
  it again. metal1's k3s lost its leader lease at 06:04:14 and was back at
  06:08:17, and copies of 13 volumes on metal1 failed between 06:05 and 06:08.
  metal2's k3s lost its lease during the 08:47 copy and restarted at 08:49.
  From 13:25 to 13:29 metal2's etcd logged 105-257 slow requests a minute,
  and 16 VolSync cache volumes lost a copy. Longhorn deleted each failed copy
  after the 30-minute stale-replica timeout, because the pause kept it from
  reusing any. At 14:30, 33 volumes ran on one copy, 32 of them on metal3:
  six live app configs backed up between 09:03 and 10:33, 20 VolSync caches
  and four old claims no pod mounts. Together they hold 7.6 GiB.
- Next bounded action: none for rebuilds. Since 16:01 no attached volume is
  degraded; Frigate and Prometheus are on one copy by choice. The 33 small
  volumes keep their second copy on metal1's drive until it is replaced.
- Until metal1's NVMe is replaced (superseded on 2026-12-28: the drive will
  not be replaced, and metal1 holds no copies; see [metal1 kept as a
  vote-only etcd member](#metal1-kept-as-a-vote-only-etcd-member-2026-12-28-utc)):
  - Replace metal1's NVMe first (ADR 0001). No placement keeps a two-copy
    volume off both P300 drives that stall, and metal1's now stalls at normal
    load.
  - During a cascade, pause rebuilds as in [Longhorn replica rebuild
    recovery](../longhorn-rebuild-recovery.md#pause-rebuilds-during-a-stall-cascade).
  - Do not rebuild a copy of tens of GiB onto any P300 voter. metal3's drive
    also stalled etcd after about 24 GiB of Frigate's copy, and Longhorn
    1.13.1 cannot slow a V1 rebuild.
  - Keep Frigate's copies off metal1 with the `frigate-copy` tag and selector.
    Frigate's recordings are nearly all Longhorn write traffic; in every
    3-minute sample from 22:30 to 23:36 the sum over all volumes matched
    Frigate's to within 0.1 MB/s. At incident close the current claim had no
    backup and the `frigate-media` source remained paused on the retired claim.
  - Do not make metal1's Longhorn node unschedulable. Longhorn reuses a failed
    copy only on a disk that allows scheduling, so all 48 metal1 copies (323
    GiB scheduled) would rebuild in full onto metal2 and metal3, which have 90
    and 56 GiB of scheduling room. metal2's drive stalled on one such rebuild
    on 2026-12-24. On 2026-12-28 the node was made unschedulable only after
    its copies had been moved one at a time (ADR 0004).
  - Longer instance-manager tolerations would keep replicas running through a
    short stall, but Longhorn's `taint-toleration` setting cannot change while
    any volume is attached. It needs a window with every workload stopped.
- Rollback: a paused rebuild limit returns to `1` with the command in the
  recovery guide or a longhorn-manager restart. After metal1's NVMe is
  replaced, follow [Frigate's copies stay off
  metal1](../longhorn-rebuild-recovery.md#frigates-copies-stay-off-metal1) to
  remove the selector, the tags and the 120% limit, then give Frigate and
  Prometheus their second copies on the new drive. None of these moves or
  deletes data.

### Retire the stalled Frigate recording backup

- The live deployment used one healthy RW copy of the current claim. The
  retired source had a podless mover Job targeting the detached, faulted claim.
  It owned that Job and its disposable cache, but not either recording claim.
- Remove the source from Git rather than restarting it on a slow or unavailable
  disk. The current recordings stay unbacked, the config backup remains
  scheduled, and the historical repository stays available for archive recovery.
- After reconciliation, confirm that the source, Job and cache are gone, both
  recording claims remain bound, and the deployment still mounts the current
  claim. There is no automatic resume when a node returns. Use the
  [archive restore procedure](backups.md#frigate-recording-backup-policy)
  instead of recreating the source to recover historical footage.

### metal2 deleting every unused image, 2026-12-27 UTC

- Impact: since k3s restarted on metal2 under the 65/55 image thresholds
  (2026-12-26 00:50, again 2026-12-27 02:46), every 5-minute kubelet image
  collection removed all unused images. containerd pulled the 208 MB VolSync
  mover image 15 times from 01:08 to 05:33 on Dec 26 and at 03:03, 03:40 and
  03:49 on Dec 27, and the 320 KB pause image before most new pods. The
  minutes after the Dec 27 pulls show 182, 611-947 and 98-146 ms average
  writes on the NVMe etcd shares. Sources: metal2's containerd log, its k3s
  journal (`image_gc_manager`, `FreeDiskSpaceFailed`) and Prometheus.
- Cause: kubelet measures the whole root filesystem. At 04:40 on Dec 27 it
  read 66-67% used: Longhorn replicas 266 GB (53%), ext4 reserved blocks
  21 GB (4%), containerd 32 GB (6%, every image in use) and about 12 GB of
  system data. Deleting unused images could never reach 55%, so each pass
  deleted all of them and freed at most 208 MB. metal3 read 53% and metal1
  20%, below the line; metal1 still runs the 75/60 values from before
  2026-12-24.
- Git: the k3s role now sets `image-gc-high-threshold=69`,
  `image-gc-low-threshold=67` and `minimum-image-ttl-duration=24h`. kubelet
  reads usage as `100 - floor(available %)`, so it starts collecting above
  68% used, under `FreshlabNodeFilesystemLow`'s 70%, and stops at 67%, which
  removes the least recently used images and keeps those in steady use. An
  unused image stays at least a day after kubelet first sees it (or since
  the last k3s restart), so a node whose Longhorn data alone passes the line,
  which Longhorn's 25% free scheduling floor allows, pulls each image at most
  once a day. `test/health/config_test.rb` keeps the threshold under the
  alert and the minimum age at a day or more.
- Apply after merge, one voter per run, metal2 first:
  `ansible-playbook -i inventories/prod.yml cluster.yml --limit metal2 --tags config`
  from `metal/`. Only `/etc/rancher/k3s/config.yaml` changes, which restarts
  k3s; the k3s version does not change. Start with all three voters Ready,
  etcd healthy on every member and no Longhorn rebuild on metal2. Before the
  next node, require metal2 Ready, no new slow WAL fsync and no
  `Removing image` in its k3s journal. metal3 and metal1 follow in separate
  runs with the same checks; until then they keep their old values.
- Verify on metal2 for 24 hours after the restart: its containerd log
  (`/var/lib/rancher/k3s/agent/containerd/containerd.log`) shows at most one
  `stop pulling image quay.io/backube/volsync` per mover digest, and the
  k3s journal shows no `Removing image` while kubelet reads 68% or less.
- Remaining risk: once metal2's data passes 68% used, every pass again
  deletes images unused for over a day, and the alert fires two points later.
  Under disk pressure kubelet cannot reclaim images younger than a day, so it
  evicts pods sooner. The pause image reads unpinned on metal2 and metal3,
  although containerd's `pinned_images.sandbox` names it; that needs its own
  fix. Separating Longhorn from the root disk (ADR 0001) gives kubelet an
  image filesystem of its own.
- Rollback: restore `65`/`55`, remove `minimum-image-ttl-duration` in the
  k3s role and rerun the same tag one voter at a time.

### Immich and Paperless backup caches off metal1, 2026-12-27 UTC

- Risk: the 1 GiB Restic caches of `immich/immich-postgres-data-v18` and
  `paperless/paperless-data` (`volsync-src-<source>-cache`) were on the
  default two-replica `longhorn` class, each with one replica on metal1 and
  one on metal3. Any successful backup would have written cache data to
  metal1's NVMe, which also holds etcd's WAL. Their movers only preferred
  metal0, which has left the cluster, so they could also run on metal1.
- Cause: VolSync v0.17.0 sets a cache claim's class only when it creates the
  claim, from `cacheStorageClassName` or else the source's `storageClassName`.
  These caches date from 2026-10-19 and 2026-12-13, before the copy class
  existed, so the 2026-12-24 class change never reached them. Every other
  source's cache is in the same state.
- Live, 07:52-07:53 UTC, one source at a time: with etcd ready, three Ready
  voters, each cache owned by its source with reclaim policy `Delete`, and
  each mover pod still waiting on its faulted 50 GiB snapshot copy, each cache
  claim and the mover pod holding it were deleted. VolSync made new empty
  caches on `longhorn-volsync-clone`; each has one healthy replica, on metal2.
  Both old volumes and their metal1 replicas are gone. The application claims
  did not change: Paperless keeps replicas on metal2 and metal3, Immich's
  database on metal1 and metal3.
- A manual patch on 2026-12-19 still co-owned the metal0 preference on
  Immich's source, so Argo CD's server-side apply would have kept it beside
  the new rule. Its `managedFields` entry was removed (metadata only; the
  generation did not change). A server-side dry run as `argocd-controller`
  then gave both sources only the new rule and the cache class.
- Git: both sources set `cacheStorageClassName: longhorn-volsync-clone` and
  require `kubernetes.io/hostname` in metal2 or metal3 for their movers. Copy
  method stays `Snapshot`; claims, repositories, schedules and retention do
  not change. `test/health/config_test.rb` fails if either source loses the
  cache class or allows a mover node outside the `volsync-copy` nodes.
- After reconciliation: VolSync cannot update a Job's pod template, so it
  deletes each waiting mover Job and creates it again with the new rule.
  Confirm both sources show the required rule and no metal0 preference, each
  mover pod runs on metal2 or metal3, and each cache is still the 2026-12-27
  claim on `longhorn-volsync-clone` with one replica. Neither backup can finish
  until metal2 or metal3 has room for a 50 GiB snapshot copy; at 07:53 they
  had 45.8 and 15.8 GiB.
- Remaining risk: a one-replica cache is unavailable while its node is down,
  and its source's backups wait; deleting the cache claim lets the next run
  start with an empty one. A mover waits Pending while neither metal2 nor
  metal3 can take it.
- Rollback: remove `cacheStorageClassName` and `moverAffinity` from both
  sources. The movers return to the default preference; the caches stay where
  they are unless their claims are deleted.

### metal1 and metal2 frozen, etcd reset to metal3, 2026-12-27 UTC

- Impact: from 13:41:44 the API at the VIP stopped answering and the VIP
  stopped answering ping. metal1's kubelet last renewed its lease at 13:41:37
  and metal2's at 13:41:42. metal3, the etcd leader at term 261, stepped down
  at 13:41:50 because neither peer answered. kube-vip renews its lease through
  the API, so the VIP went with it. The LAN path was not involved: metal3
  answered ping, SSH and 6443 from a LAN client over both the client's wired
  and Wi-Fi links throughout.
- Evidence: the independent monitor read all three nodes at 13:41:13, with
  drive temperatures 54, 53 and 50 °C and no new unsafe shutdowns, then nothing
  from metal1 or metal2. metal3's etcd logged no lost TCP stream, so neither
  peer closed its connections. At 14:20 metal2 answered ARP and ping (6-16 ms)
  but no TCP port at all, not even a reset on a closed port, and sent no
  packets of its own; metal1 answered no ARP. Wake-on-LAN from the LAN changed
  nothing and the 180 s hardware watchdog did not reset either node. This is
  the NODE-006 signature of 2026-12-12, when metal2 also kept answering ARP
  while frozen. The cause is unknown until their previous-boot journals can be
  read.
- Live, 14:17-14:19, on metal3 only: stopped k3s, copied
  `/var/lib/rancher/k3s/server/db` (1.5 GB) to
  `db.pre-reset-20261227T141724Z` beside it, checked the 12:17 snapshot zip,
  set the `server:` line aside (k3s refuses a reset while it is set), ran
  `k3s server --cluster-reset`, restored the Ansible-written config and started
  k3s. readyz passed at 14:18:26 with etcd ready, the VIP answered from the
  LAN, and `post-reset-metal3-1798381146.zip` was saved. metal1 and metal2 are
  removed etcd members. No claim, volume or replica was deleted.
- State at 14:31: metal1 and metal2 NotReady; 51 Longhorn volumes have a copy
  on metal3. Only Frigate's two older interim recording claims live on metal2
  alone; Frigate itself runs on metal3 from `frigate-media-replicated`. Home,
  photos, Frigate, Authelia, Dex and Argo CD answered 200 through `.228`.
  Plex, Paperless, Jellyfin and Kindle Weather answered 503: metal3 held
  9.3 GiB of 10.2 GiB allocatable memory in requests, and 43 pods were Pending
  for memory.
- 14:32-18:03: metal3 alone ran out of memory. Page-cache thrashing pushed
  its NVMe to 100 MB/s of reads at 79 °C, etcd reads took over 20 s, and k3s
  exited on `leaderelection lost` six times. At 18:04 the kubelet evicted
  Authelia, Immich and Grafana, which set no memory request, and the
  memory-pressure taint kept them off the node.
- Load shed at 18:12: both rollout-demo stages (Rollout and load generator),
  Kindle Weather, Jellyfin, Plex, Grafana and Kube Ops View are at 0 replicas
  in Git and live. Disney alerts was paused too and restarted at 18:22, by
  the operator's choice to keep its alerts despite the memory cost. At 18:16 Long Table and its speech
  service, which had just scheduled onto metal3, and Tautulli followed, and at
  18:18 RomM and its database and the kube-prometheus-stack Grafana. Their normal counts are 1, except the
  rollout-demo Rollout at 3 in prod and 2 in dev. No claim or volume was
  touched. The Argo CD application controller was held at 0 live from 18:12
  so it would not restore them before the Git change merged. Plex and Tautulli
  use app-local Kustomize replica overrides; their workload definitions and
  storage stay unchanged.
- At 18:22 both hosts booted. Neither previous-boot kernel journal captured
  an error during the final ten minutes before logs stopped; the physical
  freeze trigger remains unknown. After verifying the 18:17 compressed etcd
  snapshot and the surviving member, metal2 rejoined with its old database
  moved aside. Both nodes became Ready and served `readyz`, including through
  the VIP. The live etcd member list showed metal2 and metal3 as voters and
  no metal1. metal1 did not renew its lease and its runtime listed zero
  running containers. Leave it out to keep workloads off its NVMe (ADR 0001).
- Post-merge: metal1's k3s restarted and independently joined the current etcd
  cluster. The return made it eligible for scheduling, so cordon blocked new
  ordinary pods and Longhorn placements without evicting anything. This did
  not remove its vote or move existing replicas. The Argo CD application
  controller returned to one replica on metal2 and observed the merged
  revision. Its rollout completed and the API passed readiness.
- Restoration: Kindle Weather and Kube Ops View each returned with one
  Ready replica on metal2 and HTTP 200 responses. Both rollout demo stages
  returned HTTP 200, with three production replicas, two development replicas,
  and one load generator per stage, all on metal2 or metal3. The VIP passed
  readiness afterward and Longhorn reported no active rebuilds.
- Monitoring restoration: both Grafana deployments returned one Ready replica
  on metal2 and HTTP 200 from `/api/health`. The monitoring Grafana kept its
  claim, mounted it on metal2, and had healthy `RW` replicas on both eligible
  nodes. The VIP and etcd passed readiness afterward.
- Long Table restoration: start only the web deployment with a 1 GiB request
  and the original 4 GiB limit. Its web container peaked at 326 MiB in the
  available history, and the existing claim has a recent Snapshot backup and
  copies on metal2 and metal3. Leave speech at zero and disable automatic
  daily sessions so startup does not spend Claude allowance. Verify read-only
  voice and journal routes, claim identity, `RW` placement, and API readiness.
  Stop if the API reads time out, an eligible node runs low on memory or disk,
  or the claim cannot attach without metal1.
- RomM restoration: RomM and its database return with one pod each, pinned
  to metal0, the only node with memory to spare. Over the ten days before
  the pause RomM peaked at 671 MiB and MariaDB at 158 MiB. Its five claims
  keep their two copies on metal2 and metal3. Kiosk mode stays on, so the
  library opens without a sign-in. Verify `/api/heartbeat`, the library page
  without a session, both pods on metal0 and the next VolSync backups. Stop
  if a claim cannot attach on metal0 or metal0 runs low on memory.
- Remaining risk: fresh workloads must stay off metal1's NVMe. Its return
  restored a third vote, but it is not dependable capacity. Freshlab has
  frozen two voters together twice in 15 days. Remove the Plex and Tautulli
  overrides when restoring those apps, after checking their claim placement.
- Rollback: none is needed for the data. Stop k3s on metal3 and restore
  `db.pre-reset-20261227T141724Z` only if the reset itself proves damaged;
  that brings back the three-member membership and the lost quorum with it.

### metal1 kept as a vote-only etcd member, 2026-12-28 UTC

- Decision: metal1's drive will not be replaced and no memory is being
  added, so metal1 stays a third etcd voter with no workloads and no Longhorn
  copies ([ADR 0004](../adr/0004-keep-metal1-as-a-vote-only-etcd-member.md)).
  Two voters would stop the API whenever either one froze or restarted.
- Impact: none for users. Every move below kept two healthy copies of each
  volume, and no application claim, backup repository or snapshot was
  deleted.
- Live, one change at a time, each checked before the next:
  - 00:47: Frigate's config volume asked for three copies, with one on
    metal1. metal1's copy was deleted and the count set to 2, leaving copies
    on metal2 and metal3. The `eventbus-default-stan-2` pod, the last Argo
    Events pod on metal1, was deleted and restarted on metal2.
  - 00:49-00:51: nine legacy VolSync caches with a copy on metal1 were
    replaced as in [backups](backups.md): Frigate config, Authelia, autobrr,
    Disney alerts, Long Table, qBittorrent, RomM's database and assets, and the
    Frigate media restore destination.
  - 02:25: Authelia's data volume asked for three copies but had two, on
    metal2 and metal3, with nowhere to place a third. Its count was set to 2
    and it turned healthy; no data moved.
  - 02:26-02:28: the Disney alerts data and RomM config copies moved from
    metal1 to metal2. Each volume's count went to 3, the metal2 copy built in
    43 and 44 seconds with no slow etcd requests on metal2, then the count
    went back to 2 and the metal1 copy was deleted.
  - 02:29-02:30: OpenFi's, Jellyfin's and Plex's legacy caches were replaced.
    Jellyfin and Plex are at zero, so their movers wait Pending and held the
    caches open; each mover's Job was deleted after matching its owner to the
    `ReplicationSource`, and VolSync recreated the Job and a one-copy cache on
    `longhorn-volsync-clone` on metal2.
- Still on metal1 at 02:37: copies of Tautulli's config, Prowlarr's config,
  Argo CD Redis server-0's data and Jellyfin's config (6.7 GiB), plus Argo CD
  Redis server-2 and one Redis HAProxy pod.
- 02:47: metal1 froze again, before its next move started. It went NotReady
  at 02:47:12, answered no ping or SSH, and its watchdog did not restart it;
  its four copies failed at 02:47:03-02:47:13. etcd kept quorum on metal2 and
  metal3. Jellyfin's volume, detached with its app at zero, was set to
  `offlineRebuilding: disabled` so its 6.7 GiB would not rebuild unthrottled
  onto metal2 while only two voters were up. From 02:57 Longhorn rebuilt the
  three small copies onto metal2 after its replenishment wait.
- 02:53-02:55: metal1 was power-cycled at the machine, and metal0 booted at
  02:53 after two weeks away. metal1 was Ready at 02:55:37, still cordoned
  and an etcd voter. metal0's k3s agent re-registered it at 02:54:39 as a new
  node, with 27.6 GiB allocatable and without the hand-set
  `freshlab.io/network-speed` taint it had before; `enp1s0` now negotiates
  1000 Mb/s. It stays in the cluster for workloads and Longhorn copies, so it
  is in `expected_nodes` again. Argo CD Redis server-2 and HAProxy, evicted
  from metal1, scheduled onto metal0. Its pods were slow to start: 13
  minutes after boot its HDD still showed about 73% I/O pressure under
  unattended-upgrades, `fstrim` and image pulls, and containerd was timing
  out creating containers.
- 02:57-03:01: Longhorn rebuilt the `tautulli-config`, `prowlarr-config`
  and Redis server-0 copies onto metal2 one at a time, with 0-6 slow etcd
  requests a minute on metal2 at 50-55 C. With two healthy copies each, on
  metal2 and metal3, their failed metal1 copies were deleted at 03:01. No
  app mounts `tautulli-config` or `prowlarr-config`: Tautulli and Prowlarr
  use their `-restore-20261005` claims, which kept two healthy copies
  throughout.
- 03:03: metal1's Longhorn node was set to `allowScheduling: false` by hand,
  ahead of the Git change, so Jellyfin's rebuild cannot reuse or place a copy
  on metal1. Eviction stays off until metal1 holds no copies. At 03:17
  Longhorn deleted Jellyfin's failed metal1 copy by itself.
- 03:14: metal0's boot-time `fstrim` had kept its HDD about 99% busy with
  discards for 20 minutes, so containerd timed out creating sandboxes and 26
  of its 30 pods waited in `ContainerCreating`. Stopping that run let every
  pod start by 03:34, with I/O pressure down from 73% to 2%.
- 04:59-05:02: in the 45-minute gap between backups, Jellyfin's volume was
  set back to offline rebuilding under a 12 MiB/s write cap on metal2's
  instance manager. Longhorn built the second copy on metal0 in 160 seconds
  with no slow etcd requests on metal2, then the volume returned to the
  cluster setting (`ignored`) and the cap was cleared. metal1 held no
  Longhorn copies from then on, and `scripts/check-cluster-state.py` reported
  no vote-only failure.
- Git: the cluster smoke test fails while a node in `vote_only_nodes` is
  uncordoned, holds a Longhorn copy or runs a pod other than a DaemonSet
  agent, static pod or instance manager. Argo CD's Redis servers and HAProxy
  prefer separate nodes instead of requiring them, so all three of each still
  run when only metal2 and metal3 take pods, and their memory requests are
  halved to about twice their peak. metal1's Longhorn node is declared with
  `allowScheduling: false` and `evictionRequested: true`.
- After reconciliation: confirm no Redis server or HAProxy pod runs on
  metal1, Redis reports one master with sentinel quorum, Argo CD answers, and
  `scripts/check-cluster-state.py` passes its vote-only check.
- Checked 2026-12-31 17:46-17:48 UTC: the Redis servers run on metal2, metal3
  and metal0 with preferred spreading and the halved requests; server-2 is
  the one master with two online replicas, and all three sentinels name it
  and pass `SENTINEL CKQUORUM`. metal1's Longhorn node reads
  `allowScheduling: false` and `evictionRequested: true` and holds none of
  the 93 copies. metal1 runs only DaemonSet agents and kube-vip. Argo CD
  answers, and the cluster check reports no vote-only failure.
- HAProxy's rollout stalled from 05:14 UTC on 2026-12-28, leaving the
  `argocd` application Degraded while the three old pods kept serving on
  metal0, metal2 and metal3. The chart's 25% surge added a fourth pod before
  removing one, and each old pod's required anti-affinity barred it from that
  pod's node, so it stayed Pending. HAProxy now rolls one pod at a time
  (`maxSurge: 0`, `maxUnavailable: 1`), so two of three serve during a
  rollout. After reconciliation: confirm the Deployment reaches 3 updated
  and available pods off metal1 and the `argocd` application reads Healthy.
- Checked 2026-12-31 17:58-18:02 UTC: Argo CD applied the strategy at
  17:58:40 and the rollout finished at 17:59:35 with 3 updated and available
  pods, two serving throughout; `argocd` read Synced and Healthy. All three
  new pods landed on metal3. The Deployment creates each replacement in the
  same second its old pod starts stopping, and the stopping pod keeps its
  node for about 30 seconds under the old required anti-affinity, so each
  replacement could go only where no old pod stood; preferred anti-affinity
  let them share metal3. At 18:02 Redis still had one master with sentinel
  quorum, and Argo CD answered.
- 18:10-18:11 UTC: two of the metal3 pods were evicted one at a time,
  within the disruption budget. Each replacement went to the node with no
  HAProxy pod, metal0 and then metal2, and was Ready within 12 seconds. At
  18:11 one HAProxy pod ran on each of metal0, metal2 and metal3, all three
  Service endpoints were ready, Redis server-2 on metal0 was the one master
  with two replicas and sentinel quorum, and `argocd` read Healthy.
- Any later HAProxy rollout or node drain can stack the pods again:
  inter-pod anti-affinity counts a stopping pod, so a replacement can find
  every node holding one HAProxy pod and join a running one. After one, check
  `kubectl -n argocd get pods -l app=redis-ha-haproxy -o wide`. If two or
  more share a node while another schedulable node has none, evict one
  stacked pod at a time, waiting for each replacement to be Ready.
- Remaining risk: metal0 left the cluster from 2026-12-13 to 2026-12-28, and
  its Longhorn copies sit on a mechanical HDD (HW-005). Without it, metal2
  and metal3 have 19.7 GiB of allocatable memory, and losing either leaves
  every volume on one copy and one node to run every workload. While Redis runs two pods on one node,
  losing that node leaves one sentinel, below their quorum of two, so Redis
  cannot fail over until it returns. HAProxy's 64 MiB request is below its
  95 MiB peak; its limit is unchanged.
- Rollback: revert the Git change and uncordon metal1 to let workloads return;
  setting `evictionRequested: false` moves no data. Copies return to metal1
  only one volume at a time, as in the [rebuild
  guide](../longhorn-rebuild-recovery.md#metal1-holds-no-copies).

### Platform Grafana cold start, 2026-12-28 UTC

- Impact: the old pod kept serving while its replacement on metal0 took about
  16 minutes to become Ready. Liveness killed the new container twice before
  it listened. The SQLite migrations run on a fresh `emptyDir` for every new
  pod; the source of the delay on metal0 was not measured.
- Change: a 20-minute HTTP startup budget gates liveness during migrations.
  It does not change scheduling or the database health check for readiness.
- After reconciliation: confirm Argo CD synced the fix. Inspect the replacement
  pod's node, `Ready` condition, Grafana container `restartCount` and probe
  events. Expect Ready with zero restarts; also check `/api/health` reports a
  healthy database and the previous pod served until the replacement was Ready.
  If the rollout lands on another node, record that result separately from
  metal0 coverage; do not move the serving pod just to test placement.
- If the new pod is still not Ready near the startup deadline, check migration
  logs, probe events and node I/O pressure before retrying. If the probe change
  itself regresses readiness, revert it in Git and allow Argo CD to reconcile.

### Long Table speech restoration, 2026-12-28 UTC

- At 13:25 UTC, the web pod was Ready but the speech Deployment wanted zero
  replicas and its Service had no endpoint. The API and etcd passed readiness.
  Kubelet reported 22.51 GiB available on metal0, 6.41 GiB on metal2 and
  4.04 GiB on metal3. The 4.2 GiB speech peak would leave metal2 just above
  the 2 GiB soft-eviction threshold at that instant, and metal3 below it.
- Git restores one speech replica with a 4608Mi request and the original 5Gi
  limit. Only metal0 can take it. The speech container mounts only a temporary
  directory; the web Deployment, its Longhorn claim and its daily-session
  setting do not change.
- After reconciliation, confirm one Ready speech pod and one Ready Service
  endpoint on metal0. Check the worker's available memory, then verify
  speech audio and transcription through the table. Record first-request
  timings separately because each model loads on its first use. Check for
  OOM kills, restarts or new memory pressure, and rerun the cluster smoke test.
- If the worker cannot maintain headroom or speech fails after rollout,
  investigate before allowing any voter placement. Reverting the change in
  Git pauses speech again without changing table data.

### Historical monitoring Grafana folders, 2026-12-28 UTC

- Impact: the dashboard browser listed pages of Freshlab folders, but all four
  Freshlab dashboards were already in the same folder. The monitoring Grafana
  had 32 dashboards and four data sources; the platform Grafana was unaffected.
- Evidence: the paginated folder API returned 4,037 folders, including 1,345
  Freshlab roots. All 1,344 duplicate roots and their Core and Applications
  descendants were created on September 16. That burst ended when the nested
  layout was replaced with one flat Freshlab directory. Steady Prometheus
  samples from December 15 onward stayed at 4,037 across the latest rollout.
  Grafana 13.4.0 with the current provisioning files also retained the same
  folder UID through reloads and a restart with a fresh search index. No
  provisioning, storage, or restart change is warranted.
- Cleanup boundary: keep the original folder UID and its entire tree. Compare
  the folder and dashboard UID inventories before and after, and stop if the
  four dashboards do not share that folder. Limit cleanup to the dated,
  file-provisioned duplicate roots and their Core and Applications children.
  Check descendant counts for dashboards, alert and recording rules, library
  elements and variables. Delete only empty leaves, then their empty parents,
  through the Grafana folder API with UID and resource-version preconditions.
  Do not force, cascade, or edit SQLite. An occupied folder and a stale version
  both refused deletion on a disposable Grafana. Stop and re-inventory if any
  candidate differs or a delete is refused; do not retry an unknown outcome.
- Result: the cleanup removed 1,344 duplicate roots and 2,687 children. The
  folder API returned exactly the six expected remaining UIDs. The original
  Freshlab root contains the same four dashboard UIDs, all 32 dashboards and
  four data sources remain, and the running Grafana pod did not restart. The
  dashboard browser shows one Freshlab root. Links to the deleted empty copies
  no longer open; the retained folder and dashboard links did not change.
- Next routine restart: confirm the folder count stays at six and the original
  Freshlab folder still contains the four dashboards. Do not restart Grafana
  just for this check.

### Longhorn orphaned copies on metal1 and metal2, 2027-01-02 UTC

- Impact: none for users. No live volume lost data, and the total size of
  live volumes stayed flat throughout.
- metal2: Longhorn's one-day auto-deletion (`orphanResourceAutoDeletion`)
  had already removed all 13 of its orphaned copies at 18:35-18:36 UTC on
  2026-12-28, a day after metal2 rejoined. Longhorn's disk usage on metal2
  fell by 133.6 GiB to 87.4 GiB. That included the 113.5 GiB copy of the
  retired Frigate recordings claim (`pvc-1ba6512b`), whose removal was
  already chosen in [Retire the 110 GiB Frigate recordings
  claim](#retire-the-110-gib-frigate-recordings-claim). At 01:44 UTC every one
  of metal2's 47 copy directories belonged to a replica record.
- metal1: 18 directories, 12.2 GiB, remained with no orphan record. While a
  node has `evictionRequested: true`, Longhorn 1.13.1 stops looking for
  orphans on it and deletes their records as not cleanable (`NodeEvicted`)
  without deleting the data. Cordoned metal1 also runs no instance manager.
  So auto-deletion never reaches metal1 while ADR 0004 keeps it evicted.
- Checked before removal, 01:44-01:50 UTC: each directory was a stale copy of
  a live volume, last written between 05:15 and 13:41 UTC on 2026-12-27, when
  metal1 froze. Each volume had two good copies on metal2 and metal3; the
  Hermes restic cache is detached with two stopped copies. On every volume,
  metal3's copy had a newest snapshot from 2027-01-01 or 2027-01-02 on the
  same parent as the metal1 copy's newest snapshot, so the live copies carry
  on from the state metal1 held. metal3's copies kept running through the
  freeze. All but Argo CD Redis's data and the restic cache had a successful
  VolSync backup in the previous six hours.
- Live, 01:51-01:52 UTC: the 18 directories were removed one at a time,
  smallest first, through metal1's `longhorn-manager` pod. Before each one the
  script rechecked that no replica or orphan record named it, that its volume
  had two good copies elsewhere, that all three voters were Ready and that
  etcd passed readiness. Each removal took under half a second. The
  filesystem is mounted without `discard`, so no trim ran. Longhorn's
  filesystem on metal1 went from 61.3 GiB to 49.1 GiB used.
- After, 01:52 UTC: no node holds a copy directory without a replica record,
  and no orphan record exists. The one replica record without a directory is
  Plex's VolSync cache on metal2, which has never attached while Plex is at
  zero. 28 attached volumes read healthy and 31 detached volumes are
  unchanged. All four nodes are Ready and etcd passes readiness.
- Git: the Longhorn values and the [rebuild
  guide](../longhorn-rebuild-recovery.md#metal1-holds-no-copies) record that
  an evicted node keeps its orphaned copies, with the check to run.
- Remaining risk: a copy deleted while metal1 is down stays on its disk until
  someone removes it. Nothing requires it now, since metal1 holds no copies.
- Rollback: none. The removed directories held only data the live copies
  also hold.
