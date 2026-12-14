# Resilience actions outside GitOps

GitOps prevents configuration drift; it cannot repair failed hardware or
authenticate to the router. These actions are required to remove Freshlab's
remaining external single points of failure.

## Gateway continuity

The shared public gateway plus the Argo CD and Workflows gateways run two
anti-affined proxy replicas with a disruption budget. Cilium moves their VIPs
between nodes. A node can therefore fail without losing the remaining proxy;
if an endpoint is unavailable, check both the Cilium L2 lease holder and the
gateway Deployment replica count before changing DNS or route configuration.

## Hardware

1. Replace Metal1's failed NVMe; do not return the old drive to service.
2. Reseat or replace Metal0's Ethernet cable and switch port until it
   negotiates at 1 Gb/s full duplex.
3. Before the next Metal3 reboot, cordon it and verify Longhorn replica
   health. Reseat its M.2 device, inspect the socket/standoff and airflow,
   update the OptiPlex 3080 BIOS, and stress-test with PCIe ASPM disabled.
   Replace the Patriot P300, then the motherboard/socket path, if PCIe RxErr
   events recur.
4. Before re-enabling a repaired node, burn it in, verify SMART/NVMe health,
   confirm `Ready`, and confirm Longhorn replicas are healthy.

## A node is confirmed dead

Longhorn's `nodeDownPodDeletionPolicy` restarts pods that use Longhorn volumes
elsewhere, but Kubernetes never finalizes other pods on an unreachable node.
That blocks `Recreate` Deployments (Argo CD notifications and events, Kargo,
Hajimari, LibreSpeed, restic rest-server) and StatefulSets until the pod record
is removed (NODE-006). When a node is **confirmed** powered off or unreachable
(no ping, no ARP), either taint it out of service:

```shell
kubectl taint node <node> node.kubernetes.io/out-of-service=nodeshutdown:NoExecute
```

and remove the taint as soon as it is back (`kubectl taint node <node>
node.kubernetes.io/out-of-service-`), or force-remove only the blocking pods:
`kubectl delete pod -n <ns> <pod> --grace-period=0 --force`. Never do either
for a node that may still be running: its workloads would run twice.

While only two nodes are up, also expect:

- kube-prometheus-stack syncs to hang on the node-exporter DaemonSet. Terminate
  the operation and recreate the live nodes' node-exporter pods after a change.
- Memory requests near 90%: media workloads (`freshlab-media-critical`) can
  preempt lower-priority pods. Argo CD runs at `freshlab-gitops-critical`.

## DNS and network management

In UniFi, remove or update the stale LAN static DNS record that sends
`*.kleinsorge.dev` (or individual Freshlab hosts) to `192.168.1.227`. The
shared public gateway address is `192.168.1.228`. Verify both the LAN resolver
and a public resolver return the intended address before declaring the route
healthy.

## Post-maintenance verification

After each action above, run `make smoke-test`, verify the quarterly restore
drill, and confirm the dashboard has no active Longhorn, SMART, temperature,
or link-speed alerts. Do not suppress an alert merely because a symptom has
cleared; record the cause and verification in the issue ledger.
