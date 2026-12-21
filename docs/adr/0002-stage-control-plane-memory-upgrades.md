# ADR 0002: Stage two control-plane memory upgrades

- Date: 2026-12-21
- Status: Accepted design; purchase, installation, and live acceptance pending
- Tracking: https://github.com/joekleinsorge/freshlab/issues/200

## Context

With the offline worker out of service, the three control-plane nodes have
about 9.86 GiB of allocatable memory and 7 allocatable CPU cores each. The
live failure-capacity check reported 23.3 GiB of requests against a 15.8 GiB
budget after each single-node loss. CPU passed at 9.83 against 11.20 cores.

A sample during the transition to three nodes reached 30.4 GiB in regular
container requests after excluding pods still assigned to the offline
worker. This is a lower bound: it omits init containers and pod overhead.
The captured snapshot and the transition peak are different load states.

Priority changes can alter which pods run, but cannot lower the checker's
request total. Right-sizing enough to erase a 7.5 GiB gap is not supported
by the available usage history. In particular, the rebuilt Prometheus
TSDB has not demonstrated its full operating footprint.

## Decision

Start with two matched 32 GB kits, one kit per selected voter. Keep the
three voters, kubelet reservations, workload requests, and 20% reserve
unchanged. Select the order using current workload and replica placement
and verified [DIMM compatibility](../operations/storage-hardware-spec.md#memory-headroom).

The unchanged checker replayed the captured pod requests against the
following projected budgets. Each upgraded node was modeled with 16 GiB
more allocatable memory and unchanged CPU.

| Voters upgraded | Lowest memory budget after one node is lost | Captured snapshot |
|---:|---:|---|
| 0 | 15.8 GiB | Fail |
| 1 | 15.8 GiB | Fail |
| 2 | 28.6 GiB | Pass |
| 3 | 41.4 GiB | Pass |

Staging two kits saves one kit and one maintenance window up front. The
28.6 GiB worst case is below the recorded transition peak. Keep peak
validation open; consider a third kit or evidence-backed sizing if
representative demand breaches the budget. RAM does not increase CPU
capacity. Investigate a CPU failure separately rather than reducing the
reserve.

## Installation gates and acceptance

1. Do not take the first voter offline at the current load: the other two
   fail the capacity check. At the captured load they need about 9.4 GiB
   more allocatable memory before accounting for any extra DaemonSet
   requests. Qualify temporary compatible capacity first, or obtain separate
   approval for a planned reduction in service. If neither is ready, defer
   the install. Do not count the offline worker or bypass the check.
2. Before each shutdown, confirm all three voters are healthy, two will
   remain healthy, and a usable off-node etcd snapshot and current backups
   exist. Verify healthy independent copies of important Longhorn volumes
   away from the target and that workload placement, including GPUs, can
   work on the survivors. Do not overlap another reboot, storage rebuild,
   or migration. With the Freshlab context selected, require
   `python3 scripts/check-failure-capacity.py --exclude-node <node>` to pass.
3. Install on one node at a time. Verify the host sees the new RAM, the node
   regains Ready with the expected allocatable memory, and etcd, storage
   and services recover before moving on. If the node does not POST or
   recognize the RAM, reinstall its original modules. Stop rather than
   proceeding with any unverified or unhealthy voter.
4. After both installs, remove temporary capacity if used. Run
   `python3 scripts/check-failure-capacity.py` against the three voters
   during ordinary operation and representative backups or rollouts.
   Require every exclusion to pass for both CPU and memory. Record the
   measured budgets and any peak that still fails. An aggregate pass does
   not prove actual failover. Verify per-node placement and run the read-only
   `python3 scripts/node-maintenance-drill.py <node> --require-backup-load`
   preflight during active backups. An executing drill needs separate approval.
