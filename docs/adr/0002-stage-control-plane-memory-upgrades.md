# ADR 0002: Stage two control-plane memory upgrades

- Date: 2026-12-21
- Status: Accepted design; first installation window approved 2026-12-22;
  purchase, installation, and live acceptance pending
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

By 2026-12-22, Prometheus held 7.6 days of data. Each workload's highest
memory working set over the week summed to 17.7 GiB, above the 15.8 GiB
budget before any reserve for growth. Frigate, Plex, Disney alerts and
Cilium already used more than they requested. Requests that cover observed
use therefore cannot pass the 20% check on 16 GB voters.

## Decision

Start with two matched 32 GB kits, one kit per selected voter. Keep the
three voters, kubelet reservations, workload requests, and 20% reserve
unchanged. Upgrade metal2 first, then metal3, subject to verified
[DIMM compatibility](../operations/storage-hardware-spec.md#memory-headroom).
Prometheus requests 6 GiB and runs on metal1. With metal1 offline, neither
16 GB survivor has 6 GiB unrequested, so metal1 is not a first target.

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

1. The first install cannot keep the 20% reserve on the two 16 GB
   survivors. A replay of the unchanged checker on the 2026-12-22 load
   gave these requests with metal2 excluded:

   | metal1 and metal3 carry | Memory requests | 20% limit 15.8 GiB | All room 19.7 GiB |
   |---|---:|---|---|
   | Current load with backups paused | 23.3 GiB | Fail | Fail |
   | Every household app paused, Frigate included | 16.3 GiB | Fail | Pass |
   | Every household app except Frigate paused | 18.3 GiB | Fail | Pass |

   The operator approved a planned reduction in service for the metal2
   install only. Before it, merge a change that scales the household
   applications under `apps/` to zero, except Frigate and what it depends
   on (MQTT and the Intel GPU plugin), and suspends scheduled backups.
   Revert the change after metal2 has recovered. For this window, require
   `python3 scripts/check-failure-capacity.py --exclude-node metal2
   --headroom-percent 0` to pass and every displaced pod to place. Do not
   count the offline worker. The reserve gives little protection during a
   planned window, because a second voter loss would stop etcd quorum anyway.
   If temporary compatible capacity is available instead, keep the 20%
   check and pause nothing.

   A memory swap keeps metal2's disk and its Longhorn copies. Do not run
   `metal/rolling-node-maintenance.sh evacuate` for it: its 20% check stops
   it, and its Longhorn eviction would rebuild metal2's copies onto metal1.
   On 2026-12-22 rebuild writes on metal1 made it go NotReady. Cordon and
   drain metal2 without eviction. Keep replica replenishment from starting
   while metal2 is off, because its 600-second wait is shorter than the
   window. Changing that wait for the window needs its own approval.
2. Before each shutdown, confirm all three voters are healthy, two will
   remain healthy, and a usable off-node etcd snapshot and current backups
   exist. Verify healthy independent copies of important Longhorn volumes
   away from the target and that workload placement, including GPUs, can
   work on the survivors. Do not overlap another reboot, storage rebuild,
   or migration. With the Freshlab context selected, require
   `python3 scripts/check-failure-capacity.py --exclude-node <node>` to pass
   at the 20% reserve for the second install, and as gate 1 states for the
   first. With metal2 upgraded, the projected metal3 loss leaves a 28.6 GiB
   budget for 23.3 GiB of current requests.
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
