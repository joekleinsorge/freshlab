# ADR 0004: Keep metal1 as a vote-only etcd member

Date: 2026-12-28
Status: Accepted

## Context

metal1's NVMe holds its root filesystem, etcd's WAL and its Longhorn disk.
Copy and rebuild writes onto it stalled etcd on all three voters on
2026-12-24 (NODE-008 in the [hardware log](../hardware-and-cluster-issues.md)),
and on 2026-12-27 metal1 and metal2 froze together and etcd lost quorum
(NODE-009). The drive will not be replaced, and no memory is being added for
now, so ADR 0001's separate storage disk and ADR 0002's memory kits are not
coming for metal1.

Removing metal1's etcd member would leave two voters. Two voters tolerate no
failure: a freeze, k3s restart or reboot of either stops the API until etcd
is reset by hand. k3s restarted on metal2 alone on 2026-12-24 and again on
2026-12-25; each would have been an outage.

## Decision

metal1 stays a k3s server and etcd voter but carries no workloads:

- The node stays cordoned. Only DaemonSet agents, its static kube-vip pod and
  Longhorn's instance manager run there.
- Its Longhorn node is declared with `allowScheduling: false` and
  `evictionRequested: true` in `system/longhorn/values.yaml`, so no copy lands
  there and Longhorn moves away any it finds. Its copies left one at a time
  first, because eviction of a full node rebuilds every copy at once onto the
  other drives.
- Applications and their copies run on metal0, metal2 and metal3. Argo CD's
  Redis prefers, rather than requires, one server and sentinel per node, so
  all three still run when only metal2 and metal3 take pods.
- `vote_only_nodes` in `docs/operations/reliability-policy.json` makes the
  cluster smoke test fail if metal1 is uncordoned, holds a Longhorn copy or
  runs any other pod.

## Consequences

etcd keeps three voters and survives the loss of any one node. metal1 stays
powered and keeps one copy of etcd's data on its drive. If that drive stalls
while metal1 leads etcd, writes pause until metal2 and metal3 elect a new
leader.

Workloads get metal0's 27.6 GiB of allocatable memory beside metal2's and
metal3's 19.7 GiB. metal0 rejoined on 2026-12-28 after two weeks out of the
cluster. Its link negotiates 1000 Mb/s, but its Longhorn copies sit on a
mechanical HDD (HW-005), the cluster's slowest storage. Without metal0, losing
metal2 or metal3 leaves one node to run every workload and every volume on a
single copy until that node returns. While Redis runs two pods on one node,
losing that node leaves one sentinel, below their quorum of two, so Redis
cannot fail over until the node returns.

To reverse it once metal1 has a drive that can take rebuild writes, uncordon
it, set its Longhorn node back to `allowScheduling: true` and
`evictionRequested: false`, remove it from `vote_only_nodes`, and add copies
one volume at a time as in the [rebuild guide](../longhorn-rebuild-recovery.md).
