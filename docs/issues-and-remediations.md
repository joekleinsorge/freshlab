# Freshlab issue and remediation ledger

Last reviewed: 2026-09-25

This is the consolidated record of issues surfaced in Freshlab task history and
of the Git changes made to correct them. It is an index of *material incidents
and regressions*, not a verbatim changelog: routine dependency upgrades,
bootstrap commits, and formatting-only commits are intentionally excluded.

For hardware evidence and longer-lived risks, see
[hardware-and-cluster-issues.md](hardware-and-cluster-issues.md). For the
September 21 recovery procedure, see
[cluster-health-recovery.md](cluster-health-recovery.md).

## Current state and open follow-up

| Area | State | What remains |
|---|---|---|
| Longhorn rebuild queue | **Resolved** | Cleared surplus replacements while retaining healthy sources; corrected timeout value types and added storage health to smoke checks in `de8fc52`. Every active volume is healthy and the full cluster/40-endpoint smoke test passes. See [rebuild recovery](longhorn-rebuild-recovery.md). |
| Shared public ingress | **Mitigated; verification pending** | The Istio gateway was evicted during a capacity event and could not reschedule on the remaining eligible nodes. Commit `1bf9f1b` adds a GitOps gateway-infrastructure overlay that tolerates `metal0`'s low-bandwidth taint, so the essential 64 MiB gateway can schedule during control-plane pressure. Confirm a Ready gateway pod and successful external routes after reconciliation before declaring the incident closed. |
| LAN DNS | **Mitigated in Git; verify after reconciliation** | The UniFi override now answers `.228`, the shared gateway, for every `*.kleinsorge.dev` name. That fixed Kindle Weather but sent the Argo CD, Argo CD MCP and Workflows hosts to a gateway without their routes, so LAN clients and the smoke-test runner got 404 from December 19. Those hosts are now also attached to the shared gateway (see [resilience](operations/resilience.md#dns-and-network-management)). Confirm 200/401 from a cluster host once Argo CD applies the change. |
| Frigate storage / metal0 filesystem | **Recovered; root cause open** | The recording volume was recovered after an R/W timeout and read-only remount. Investigate the metal0/metal3 replica path, cable/switch speed, and storage latency before treating it as permanently resolved. |
| Longhorn weekly trim | **GitOps change; verify the next run** | Seven orphan snapshot tickets across six volumes outlived their snapshots. Three unmounted volumes caused the failed trim. The [SRE handoff](operations/sre-handoff.md#longhorn-filesystem-trim-and-snapshot-tickets-2026-12-21-utc) records the mount and engine guards, ticket cleanup and rollout checks. Reloader started an unscheduled trim when the change created the script ConfigMap; the maintenance ConfigMap and CronJobs now opt out of Reloader, so only the schedules start their Jobs. A cleanup run failed on 2026-12-22 when the API server answered its first request with 429; the script now retries 429s with backoff. |
| metal1 root and Plex configuration space (2026-12-24) | **GitOps and Ansible change; apply one voter at a time** | metal1's root reached 29.4% free with 141 GiB of container images, 79 of 387 in use, because kubelet only collected images above 75% used while `FreshlabNodeFilesystemLow` fires at 70%. The k3s role now collects at 65% and stops at 55%, and a health test keeps the threshold below the alert. The Plex configuration claim grows online from 15 to 25 GiB. A removed 66.6 GiB Longhorn snapshot on Frigate's interim volume needs a filesystem trim. See the [SRE handoff](operations/sre-handoff.md#metal1-root-and-plex-configuration-space-2026-12-24-utc). |
| Longhorn scheduling on metal2 | **GitOps change; verify replica placement after reconciliation** | The scheduling exclusion left Authelia data and Frigate config with three writable replicas on only two hosts. The [SRE handoff](operations/sre-handoff.md#metal2-longhorn-scheduling-2026-12-21-utc) records the clean 24-hour window, the Git change and the criteria for a third independent copy. |
| Longhorn rebuild loop on brief node drops | **GitOps change; verify after reconciliation** | Replica auto-balance built a full copy whenever a Longhorn node was briefly not ready or unschedulable and deleted a copy when the node returned. On 2026-12-22 the rebuild writes knocked metal1 NotReady twice, which started each next round. Auto-balance is now disabled; failed copies still rebuild after the 600 s wait. Rebalancing is a manual step in the [rebuild recovery](longhorn-rebuild-recovery.md#replica-auto-balance-is-disabled) guide. A full-size rebuild onto a heatsink-less P300 still heats it to about 78 °C, so heatsinks and separate Longhorn disks remain open (NODE-007, HW-007). |
| VolSync backup copies stalling metal1 (2026-12-24) | **GitOps change; verified on the first backups and a restore drill** | Each Snapshot-mode backup made Longhorn write a full temporary copy and then rebuild it onto a second node. On 2026-12-24 Plex and Jellyfin config copies landing on metal1 saturated its NVMe, which etcd shares, and the node went NotReady. Plex and Jellyfin config now back up with `copyMethod: Direct` beside their apps, and every other source's temporary copy uses the one-replica `longhorn-volsync-clone` class. See the [SRE handoff](operations/sre-handoff.md#volsync-backup-copies-stalling-metal1-2026-12-24-utc). The first runs after reconciliation made one-replica copies with no rebuild, Jellyfin's Direct run made no copy, and metal1 stayed Ready. Plex's first Direct run succeeded on 2026-12-25. On 2026-12-26 the [Plex and Jellyfin restore drill](operations/backups.md#plex-and-jellyfin-drill-manual) restored both backups, and their databases passed an integrity check ([SRE handoff](operations/sre-handoff.md#plex-and-jellyfin-restore-drill-2026-12-26-utc)). On 2026-12-25 every one-replica copy was landing on metal1, the only disk with unscheduled space, and stalling etcd; the class now requires the `volsync-copy` Longhorn tag, which only metal2 and metal3 carry ([SRE handoff](operations/sre-handoff.md#volsync-backup-copies-placed-on-metal1-2026-12-25-utc)). The first four copies after reconciliation landed on metal2 and metal3 with etcd quiet. The monthly Paperless and Immich drills' claims and every restore's restic cache now use the same class ([SRE handoff](operations/sre-handoff.md#restore-drill-claims-and-caches-off-metal1-2026-12-26-utc)). Replacing metal1's NVMe (ADR 0001) remains the durable fix. |
| metal1 drive stall and Longhorn rebuild cascade (2026-12-24) | **Open; Frigate kept off metal1 in Git, Prometheus on one copy, drive replacement pending** | At 23:24 UTC metal1's NVMe left writes unanswered for 30 s at its normal 2 MB/s load, with no copy or rebuild running. After five minutes NotReady, Kubernetes evicted metal1's Longhorn instance manager, which stopped all 44 of its replicas. A new 22 GiB Prometheus copy then saturated metal2's NVMe, metal2 went NotReady and lost its instance manager the same way, and Frigate's recording volume faulted until Longhorn salvaged it from metal2. A single Frigate rebuild onto metal1 on 2026-12-25 brought the stall back, so Frigate's copies are now [kept on metal2 and metal3](longhorn-rebuild-recovery.md#frigates-copies-stay-off-metal1). Prometheus runs on one copy, on metal3, and Frigate on one copy, on metal2, until the drive is replaced. The [rebuild recovery](longhorn-rebuild-recovery.md#pause-rebuilds-during-a-stall-cascade) guide explains how to pause rebuilds during such a cascade, and the [SRE handoff](operations/sre-handoff.md#metal1-drive-stall-and-rebuild-cascade-2026-12-24-utc) records the evidence and the interim rules. Replacing metal1's NVMe (ADR 0001) is the fix (NODE-008). |
| Long Table speech scheduling | **GitOps change; verify after reconciliation** | The speech Deployment requested 3Gi of memory, which no voter had free, so its pod stayed Pending, the `long-table` Argo CD application read Degraded, and every main smoke run timed out on 2026-12-22. The request is now 2Gi, which fits metal3; the limit stays 5Gi. Measured use and the eviction risk once both speech models load are in the [app README](../apps/long-table/README.md#speech-memory). Confirm the pod is Ready and main's smoke run passes, and raise the request after the voter memory upgrade. |
| Plex backup mover scheduling (2026-12-25) | **GitOps change; verified on the first run** | The Plex configuration mover runs beside Plex on metal1 and requested 2Gi of memory, but metal1 had 1952Mi unrequested, so its 2026-12-25 run stayed Pending and the backup went stale. The request is now 512Mi, above the 295 MiB peak of its last 18 runs; the 6Gi limit stays for Restic's prune. See the [SRE handoff](operations/sre-handoff.md#plex-backup-mover-memory-2026-12-25-utc). The first run after reconciliation completed on metal1 with a prune at a 383 MiB peak, and the host health timer stopped reporting the backup as stale. |
| Offline worker blocking smoke | **Worker removed; scheduled checks need verification** | Kubernetes no longer schedules or counts the unavailable worker. The three voters remain up. Its old Frigate and Prometheus claims are still Bound and their only Longhorn replicas are preserved. See the [SRE handoff](operations/sre-handoff.md#three-node-operation-2026-12-20-utc). |
| Hardware risks | **Open** | Control-plane NVMe drives (metal1/2/3) upgraded to brand new 512 GB Patriot P300 SSDs. Metal0's 100 Mb/s link, metal2 NVMe operating thermals (78°C), and capacity items remain tracked in the hardware log. |
| Tailscale router | **Blocked externally** | Replicas remain disabled because the prior authentication key was invalid; a fresh authorized key is required before re-enabling it. |

## Incident and fix history

### Cluster foundation, storage, and observability

| Issue | Impact / diagnosis | Completed remediation | Evidence |
|---|---|---|---|
| Cilium and Istio CNI conflicted; telemetry and single-writer workloads did not roll out reliably | Node networking and observability agents were unstable; RWO workloads could deadlock during updates. | Preserved the custom Cilium CNI, corrected collector host metrics/kubelet endpoints, and used safe rollout handling for RWO workloads. | `a523988`, `f6448a7`, `c77a893`, `002d74a`, `24785d8`, `4a5c824`, `37cb053`, `a6025fc`, `a9965c2` |
| Prometheus restart loops, excessive memory pressure, and bad/missing scrape targets | Dashboards and alerts could be incomplete or unavailable. | Moved Prometheus toward the high-memory node, set resource headroom, prevented Reloader-induced restarts, restored probes, extended scrape timeout, and repaired target configuration. | `fbb29a3`, `b8590b8`, `be08a34`, `478ae60`, `332f36f` |
| Grafana showed “No data” across the Freshlab dashboard | A stuck terminating Prometheus pod prevented the StatefulSet from coming up, despite Grafana/exporters being healthy. | Recovered the Prometheus workload while retaining its bound PVC; the task later verified Prometheus `2/2 Running` and queries returning data. | Task: **Inspect Freshlab Grafana dashboard**; existing recovery record `OBS-001` |
| Grafana datasource collisions and dashboard fragmentation | Datasource provisioning could select multiple defaults; dashboards were hard to navigate. | Consolidated the datasource provisioner, allowed migrations, aligned retained configuration, and replaced/organized dashboards. | `7667b55`, `3d6e5b6`, `0eb5ff5`, `a6d4c6f`, `138601b`, `70f1dc7`, `a24379c` |
| Node health and storage faults | Metal1's NVMe failed; metal3 suffered slow-disk/restart symptoms; metal0 had a 100 Mb/s link and a Frigate volume timed out/remounted read-only. | Upgraded all control-plane nodes (metal1/2/3) to brand new 512 GB Patriot P300 NVMe SSDs; returned metal1 to scheduling with root and etcd on NVMe; persisted storage diagnostics, added node observability, moved critical workloads away from constrained capacity, and increased Frigate headroom/placement. Metal0 link speed and metal2 thermals remain tracked. | `9e79c70`, `fa63b13`, `0ab89d8`, `2fb7d85`, `5cc6b62`, `ba908a4`; hardware log `HW-001`–`HW-007`, `STO-002`, `RES-013` |
| Longhorn ticket cleanup failed on a Kubernetes API 429 (2026-12-22) | The 18:45 UTC `freshlab-snapshot-ticket-cleanup` run exited on its first request, a list of Longhorn snapshots, with HTTP 429, and changed nothing; the Jobs have `backoffLimit: 0`. There was no flow-control rejection. Each API server builds the cache for a custom resource on the first request it receives for it, and answers 429 with `Retry-After: 1` until the cache is full. Only the controller-manager leader's API server (metal3) builds every cache at start. metal1's API server had restarted at 10:14 UTC, and this run was the first client to list Longhorn snapshots through it. kubectl and controllers retry such answers; the maintenance script did not, and the weekly trim makes the same calls. | `storage-maintenance.py` retries a 429 up to five times, waiting 1, 2, 4, 8 and 16 s or the server's longer `Retry-After` (at most 30 s), and logs the server's reason. Other errors still fail the run. The health tests drive the retry against a local API. | Prometheus on 2026-12-22: no `apiserver_flowcontrol_rejected_requests_total` series on any API server; the only Longhorn 429 lists after startup appear in the same scrape as that API server's first `apiserver_watch_cache_initializations_total` sample for the resource (snapshots on metal1 at 18:46, engineimages on metal1 at 01:54 on 2026-12-23). On a throwaway k3s 1.36.7 server without the controllers that build every cache at start, main's cleanup and trim Jobs failed on `429 storage is (re)initializing`; with the retry both completed after one 1 s wait per resource. |

### GitOps, routing, and platform control plane

| Issue | Impact / diagnosis | Completed remediation | Evidence |
|---|---|---|---|
| Legacy Ingresses conflicted with Gateway API/ambient routing | Routes carried stale or missing load-balancer state, and ExternalDNS could publish incorrect targets. | Removed conflicting legacy Ingresses, centralized routes on the shared Gateway, pinned specific gateway targets where needed, and normalized controller-owned fields. | `7fbeee2`, `484d1b2`, `5afda30`, `a84499e`, `cbd5441`, `d40caab` |
| Argo CD could not consistently render or reconcile applications | Missing vendored Helm dependencies, missing KSOPS access, controller memory exhaustion, generated-app sync settings, and controller-managed drift blocked reconciliation. | Vendored chart dependencies, exposed KSOPS, increased controller capacity, enabled generated/static app sync, and added targeted drift ignores. | `bdbcbae`, `42ba13b`, `c08629f`, `df49588`, `83c7dfe`, `a974485`, `da6262c`, `975108e`, `fd65332` |
| Argo Rollouts routing could be lost during sync | Service routing changed unexpectedly during GitOps reconciliation. | Made controller replacement one-time, set the Rollouts dashboard/migration correctly, and preserved service routing. | `19c54c3`, `a6eb50e`, `6e3925e` |
| Argo sample workflow overloaded etcd/control-plane capacity | Repeated per-minute runs contributed avoidable control-plane load. | Removed the runaway workflow and corrected Argo controller scheduling/capacity. | Recovery task summary; `fd65332` |
| Namespace ownership, labels, and ambient-mesh policy disagreed | Required namespaces were not consistently created/labeled; exceptions for GPU/VPN and health-probe routing could not be enforced. | Reconciled policy/gateway ownership, labeled secret-owned namespaces for ambient mode, excluded probe-sensitive apps, and documented regression tests. | `4479bd8`, `091fc9f`, `6ea0d91`; [cluster health recovery](cluster-health-recovery.md) |
| Longhorn snapshot CRD version mismatch | Stored `v1alpha1` versions conflicted with desired `v1beta2` storage versions. | Retained the old version until empty resources and stored-version metadata were verified, then converged the schema without deleting data. | `2d7fa10`; [cluster health recovery](cluster-health-recovery.md) |

### Media, authentication, and application workloads

| Issue | Impact / diagnosis | Completed remediation | Evidence |
|---|---|---|---|
| Frigate had no alerts or detections after the 0.18 upgrade | Both cameras streamed normally, but the installed 0.18.1 detection configuration defaults `enabled` to `false`. The Helm configuration omitted this flag, leaving the OpenVINO detector idle. | Explicitly enable detection globally in Helm values and check each camera's effective setting in the configuration regression suite. Restore both live camera detection toggles through Frigate's API, which persists them across restarts. | 2026-10-21: both cameras reported detection enabled and nonzero detection FPS after recovery; Helm lint and health configuration checks passed. |
| Frigate stopped recording when its interim media volume filled (2026-12-19) | The back camera reports motion in every segment, so one day of motion retention needs about 60 GiB, plus about 5 GiB a day of alert and detection clips. The 40 GiB interim claim depended on Frigate's emergency cleanup, which worked from a database view frozen since the previous evening, cleared nothing and let the disk fill. | Sized the interim claim at 110 GiB and added a configuration regression check that fails when the media claim cannot hold the configured retention with 25% free. The restore claim and its paused backup are untouched. | Recording resumed at 09:12 UTC, before the change, when the cleanup's view released by itself. Confirm the expanded claim and steady free space after reconciliation; see the [SRE handoff](operations/sre-handoff.md). |
| Frigate's config claim was filling and the front camera's recorder restarted every 90 seconds (2026-12-19) | A read transaction held open in Frigate's main process stopped the SQLite WAL from resetting; it reached 595 MB and left about ten hours before the 1 GiB config claim filled. A segment stranded in the tmpfs cache by the earlier full media disk was republished as the front camera's latest valid segment, so its watchdog kept restarting the recorder. | Restarted Frigate through Argo CD with a pod annotation, which drops the read transaction and the cache, and grew the config claim to 2 GiB so a recurring stall gives about two days of warning. | Before: WAL 595 MB, 332 MiB free, read mark 1 held by the main process in every sample, 200 front watchdog restarts from 08:40. Confirm after reconciliation; see the [SRE handoff](operations/sre-handoff.md). |
| Frigate's interim recordings had one Longhorn copy (2026-12-22) | The interim media claim had no backup and a replica count of 1 set live, so losing the node holding it would stop recording. Rebuilding its 112 GiB onto metal1 was twice followed by metal1 going NotReady. | Moved Frigate to a new 110 GiB claim on the two-copy class, whose copies start empty, and kept the old claim detached until its recordings age out. The reliability policy requires two copies on separate nodes for claims without a backup, and the configuration test requires such an entry for Frigate's media claim. Recordings from before the switch no longer play. | 2026-12-22: from 14:49 UTC the new claim had two healthy RW copies, on metal1 and metal2, and Frigate wrote new segments for both cameras to it. The old claim stayed detached with its copy on metal2. metal1 stayed Ready with no slow etcd fdatasyncs for the following hour; see the [SRE handoff](operations/sre-handoff.md). |
| Frigate's media backup still targeted a retired claim | A paused source owned a stalled Job on the detached archive, while the current recording claim had no backup. Bulk recording reads had already stalled a control-plane node. | Retire the source without restarting backups. Keep both claims, the historical repository, and the separate Frigate config backup. | See [what to check after reconciliation](operations/sre-handoff.md#retire-the-stalled-frigate-recording-backup). |
| Plex GPU, transcoding, optimized versions, and PVC expansion issues | GPU allocation/permissions blocked transcode verification; an immutable claim template and storage expansion required careful handling. | Corrected device allocation and smoke permissions, added backup/transcode safeguards, allowed optimized media versions, ignored immutable claim-template drift, and restarted Plex after PVC expansion. | `bf0ef9f`, `1c8097d`, `6abb6b1`, `bdd0953`, `cbc625f`, `a7eb2a3` |
| Plex configuration backup failures | Restic credentials/repository paths and user permissions were wrong; stale locks and jobs blocked new VolSync runs. | Repaired credentials and repository isolation/paths, ran backups as the Plex user, avoided repeated ownership scans, and removed stale Restic locks/failed jobs during recovery. | `028fc05`, `b4da4c3`, `d7d6b1c`, `afb3f49`, `19f5a72`; tasks **Check Plex health and usage** and **Check cluster and app health** |
| Plex “changes could not be saved” | The Plex library-folder change failed through the deployed instance. | The task history records continued live investigation and later health checks; durable related fixes cover Plex storage/backup/GPU safeguards. A single final causal commit for the UI save error was not identified, so this item should remain a symptom reference rather than a claimed closed fix. | Task: **Fix Plex library save error** |
| Media OIDC gateway failed health checks or callbacks | Protected apps could not reach the gateway correctly; cross-subdomain login flow failed. | Made health checks reachable, set the health-probe host, restarted configuration changes, allowed cross-subdomain callback and protected-app reachability, and declared route defaults. | `6880b97`, `2c3db44`, `6ad8f17`, `f6f14cf`, `ad1e375`, `20fe28e`, `d7afed2` |
| Immich and Frigate experienced application/storage/probe faults | Workloads were unhealthy or inaccessible after storage/network changes. | Recovered Immich and mounted media; repaired Frigate ingress/static paths, MQTT, persistence, capacity, retention, and probe merge behavior. | `fde9dfd`, `5826231`, `164cccd`, `32dc001`, `b70bc77`, `50cd3c6`, `9a0f1fe`, `0a6f354`, `ca24548`, `8ab8807`, `ba908a4` |
| qBittorrent and PairDrop deployment defects | qBittorrent used a wrong/unsupported network or export; PairDrop required init privileges. | Used the existing media NFS export and PIA OpenVPN/Gluetun configuration; allowed LinuxServer init privileges. Retired PairDrop was subsequently removed from GitOps. | `417cc8a`, `7433490`, `4041881`, `aa81c98`, `f4e7916` |
| RomM used nonportable host-path storage | The workload was not portable/recoverable across nodes. | Replaced host paths with persistent storage. | `1441e76` |
| RomM hid Game Boy playback and returned network errors for existing ROMs | Game Boy folders had unrecognized platform slugs; 512 game records lacked file index entries, causing content requests for Tetris and NHL Breakaway 99 to return 404. | Persisted canonical platform bindings and ran Quick Scan across all 533 games. Verified every indexed file was readable and representative games booted on all five browser-supported platforms in the library. | `24f1f84`; [playback recovery](romm-playback.md); issue #199 |
| Recyclarr replayed stale outage jobs | Historical failures kept producing degraded/outage signals. | Prevented stale failures from being replayed and corrected the namespace bootstrap. | `61abe54`, `1b5a7d2` |

### Security, secrets, and access

| Issue | Impact / diagnosis | Completed remediation | Evidence |
|---|---|---|---|
| App secrets were inconsistently managed/encrypted | Apps and dashboards could miss secrets; Disney Alerts SOPS metadata/data format was invalid. | Replaced external-secrets usage with SOPS-managed app secrets, wired dashboard/Recyclarr secrets, repaired and re-encrypted Disney metadata while preserving encrypted data format. | `038c2be`, `10c1cb5`, `b28f9b8`, `2667a17`, `54062e5` |
| Dex/OIDC login paths failed for Argo, media, Hermes, and Disney Alerts | CLI callback/client visibility and web login could fail. | Marked the Argo CLI client public, allowed its callback, enabled media/Hermes login routes, pinned compatible OIDC images, and added the Disney Alerts client. | `4b6ffc5`, `59b2914`, `003d32f`, `77b2755`, `86f11d7`, `e642f8d` |
| Kargo SSO Login never worked (found 2026-12-23) | Kargo's UI fetches Dex's discovery document and exchanges its PKCE code from the browser. Dex sent no CORS headers, so the browser blocked the request and the login page showed "OIDC: Failed to fetch" before reaching Dex. | Listed the Kargo origin in Dex `web.allowedOrigins`; `test/health/config_test.rb` checks it against Kargo's API host. | `platform/dex/values.yaml`; [access](gitops-operations.md#access) |
| Rollout demo Promote clicks never reached prod (found 2026-12-24) | The clicks created Promotions for the dev Stage, because every promote action on a Stage card deploys into that Stage. Dev already ran 1.1.0, so each reported Succeeded and prod stayed on 1.0.0 with no current Freight. Kargo 1.12 shows **Promote to downstream** only on a Stage with more than one downstream Stage, so dev's menu cannot reach prod. Prod's Stage, its link from dev and its Argo CD application were correct. | Promoted 1.1.0 to prod from the prod Stage; the README demo script and the Kargo promotions section now name the prod card's **Instant promote from upstream** and the rollout portal's **Promote X to prod**. | `5d361a9` (Kargo's prod deploy); [demo scripts](../apps/rollout-demo/README.md#demo-scripts), [Kargo promotions](gitops-operations.md#kargo-promotions) |
| Kargo could not push rollout demo deploys (found 2026-12-23) | The setup step that adds Kargo's Git credential was never done, so dev's first promotion failed at `git push` with "could not read Username". Kargo then recorded 1.0.0 as running and verified nowhere, prod had nothing to promote, and auto-promotion does not retry an errored Promotion. Kindle Weather's Kargo project had the same gap, though no promotion had been tried. | Added `kargo-rollout-demo-git` and `kargo-kindle-weather-git` (one fine-grained token limited to Contents read/write on this repository) to `freshlab-secrets`; `test/health/config_test.rb` checks every Kargo project that pushes has a generated Git credential. The errored dev Promotion must be retried once the Secret syncs. | `freshlab-secrets/kargo-rollout-demo-git.sops.yaml`, `freshlab-secrets/kargo-kindle-weather-git.sops.yaml`; [setup](../apps/rollout-demo/README.md#one-time-setup) |
| Argo Workflows could not access its SSO secret or write results | Workflows failed before or during result reporting. | Granted SSO secret access and configured a least-privilege default executor. | `ede140a`; [cluster health recovery](cluster-health-recovery.md) |

### Alert quality, DNS, and operations

| Issue | Impact / diagnosis | Completed remediation | Evidence |
|---|---|---|---|
| Alert email was too noisy | Warning/info and resolved messages obscured actionable incidents. | Restricted email to sustained critical alerts, suppressed warning/info and resolved emails, grouped alerts, and limited repeats. | `427a8e6`; task **Reduce unnecessary alerts** |
| Duplicate/low-value alerts and Immich probe instability | Operators received redundant notifications and unreliable health signals. | Reduced duplicate alerts, stabilized Immich probes, removed obsolete collector metrics, and documented the workload/PVC-aware smoke check. | `bcc61ff`, `37b30ed`, `d22ddba`; [cluster health recovery](cluster-health-recovery.md) |
| ExternalDNS did not consistently publish the active shared-gateway address; the public gateway was later evicted and unschedulable | Public records could point at a stale/nonfunctional ingress; when the gateway pod was evicted, every public app at the shared address was unavailable. | Switched to the active annotation prefix, published DNS at gateway scope, hardened DNS/node-filesystem monitoring, aligned ingress inventory to the gateway address, and added an Istio infrastructure overlay so the essential gateway can tolerate metal0 during control-plane pressure. | `5205813`, `76eee61`, `2f3cd01`, `57d07a6`, `1bf9f1b` |
| System DaemonSets and Longhorn updates increased risk on constrained nodes | Essential agents could be unschedulable or Longhorn managers could roll simultaneously. | Allowed essential system DaemonSets on the low-bandwidth node and configured sequential Longhorn manager rollouts. | `7d84e6c`, `27b3c69` |
| VolSync secret bundle emitted empty YAML documents and retained an obsolete Ollama secret | GitOps rendering could fail or retain retired configuration. | Filtered empty documents and removed the stale Ollama VolSync secret/source. | `b42a529`, `523020e`, `3108f99` |

## How this ledger was assembled

- Reviewed all currently listed Freshlab project tasks plus the two task threads
  whose working directory is Freshlab. The task titles used as direct evidence
  are: **Investigate and resolve alerts**, **Fix Plex library save error**,
  **Inspect Freshlab Grafana dashboard**, **Reduce unnecessary alerts**,
  **Check Plex health and usage**, **Check cluster and app health**, and
  **Troubleshoot Plex Freshlab**.
- Reviewed the repository's full reachable Git history. Commit references above
  are short hashes and can be inspected with `git show <hash>`.
- Did not treat a task title or a commit beginning with `fix:` as proof by
  itself. Where a final verified outcome was absent, the entry is explicitly
  marked open, in progress, blocked, or symptom-only.

## Operating rule

When an incident is discovered, add it to the hardware log if it is a
long-lived risk; add or update an entry here when a durable Git change is made.
Record the triggering evidence, the deployed commit, verification performed,
and any condition that prevents declaring the incident resolved. Never include
credentials, access keys, or decrypted secret values.

## 2026-11-03 validation and workload recovery

Local manifest validation now supplies the Cilium policy schema from the version
pinned by Ansible and the CRD schema from Kubernetes 1.36.0 OpenAPI. Generated
custom-resource schemas accept Kubernetes' implicit `apiVersion`, `kind`, and
`metadata` fields while retaining strict application-field validation. Dependency
builds run on temporary chart copies so validation cannot remove vendored archives.
An ignored local Node Feature Discovery lock still referenced 0.18.3; regenerating
it with `helm dependency update system/node-feature-discovery` aligned it with the
declared 0.19.0 dependency.

Live checks found Frigate's direct media backup pending for more than two days:
it must share metal3 with Frigate, but memory requests occupied 99% of that node.
The prepared Argo CD controller request is 2 GiB per replica (previously 4 GiB),
with the 8 GiB limit retained. Observed usage was approximately 1 GiB on the active
controller and 42 MiB on the other replica. This releases scheduling capacity
without changing PVCs, replica counts, backup retention, or stored data.

qBittorrent's VPN passed an HTTPS request to a literal IP through a Netherlands
exit, while DNS queries to its local resolver timed out. Internal tunnel reconnects
continued without recovering DNS. The prepared Gluetun startup and liveness probes
restart the sidecar after sustained failure; readiness still excludes an unhealthy
VPN from service. Startup allows five minutes; liveness allows two minutes of
failure before restarting.

The two application configuration fixes were published as `95c83d5` after
operator approval. Frigate media backup resumed on metal3. The failing CSI
attacher was replaced; its replacement on metal1 is Ready without restarts.
One Argo repo-server also had a crashing Kustomize binary whose checksum differed
from the working replica. Replacing that Pod restored manifest generation.

Further investigation found kernel memory-management corruption on metal0:
invalid swap entries despite no active swap, invalid RSS counters, and runtime
crashes in multiple workloads. At 11:11:10 EST, systemd logged a segmentation
fault and froze execution, preventing Pod termination, SSH session setup, and
service control despite the node lease still updating. The worker was cordoned
with approval. A service restart could not reach systemd. The operator then
approved a reboot of metal0 only, after flushing filesystem writes; all three
control-plane members remained Ready. The underlying hardware or kernel cause
of the corruption is not yet established. Preserve this distinction when
assessing recovery; a successful reboot alone does not explain the corruption.

Metal2 remains cordoned from earlier storage recovery. Its root filesystem has
135 GiB available and the original 5,236,352 reserved ext4 blocks are restored.
All four nodes report Ready. Confirm snapshot purge completion and current storage
health before returning metal2 to scheduling. Re-run the smoke test and verify a
fresh Frigate media backup after reconciliation before closing this incident.
