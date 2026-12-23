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
