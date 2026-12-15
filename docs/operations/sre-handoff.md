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

1. Restore metal0 power and check POST, root media, kernel, previous boot
   and memory integrity before scheduling workloads. Preserve both stranded
   volumes. Check fresh leases and storage before considering any cleanup.
2. Keep Frigate on interim storage until its current data and the previous
   recording set have verified recovery paths. The interim volume had a
   single RW replica on metal3 and no direct VolSync source. The original
   backup is intentionally paused. Do not redirect its backup repository.
3. Authelia and Frigate config each had two RW copies out of three. metal2
   remains excluded for storage. Recheck the exclusion, link errors, thermal
   trends, free capacity and WAL stalls before changing it. Follow
   scripts/reconcile-storage-policy.py in report mode first. Its readiness
   gate blocks replica increases for RomM while metal0 is down. RomM is
   parked, with a 503 on its route and one assets replica. Confirm the new
   backup and redundancy before restoring availability.
4. Recheck N+1 scheduling after physical recovery. No drain or stress test
   while a node is unavailable. Keep the NAS library, Restic and Budget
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
