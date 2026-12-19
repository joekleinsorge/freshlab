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

1. RES-013 supersedes the old metal1 failed-drive instruction. All three
   voters were verified on Patriot P300 drives by September 25, 2026 EDT.
   Match the current boot, disk, controller and error timestamps before
   recommending replacement. See [the incident ledger](../hardware-and-cluster-issues.md).
2. For metal0, establish power and POST before diagnosing its Ethernet link.
   Do not disconnect a running voter for an adapter test. Verify link
   negotiation after boot and compare its current disk with inventory.
3. Investigate recurring PCIe errors with the current boot journal, SMART,
   thermal readings, link topology and latency. Check replica placement
   and quorum before any maintenance. Avoid stress tests during recovery.
4. Before re-enabling a repaired node, verify disk health, memory, Ready
   conditions, watchdog state, storage placement and backup freshness.

## A node is confirmed dead

Longhorn's `nodeDownPodDeletionPolicy` restarts pods that use Longhorn volumes
elsewhere, but Kubernetes never finalizes other pods on an unreachable node.
That blocks `Recreate` Deployments (Argo CD notifications and events, Kargo,
Hajimari, LibreSpeed, restic rest-server) and StatefulSets until the pod record
is removed (NODE-006). No ping or ARP response can also mean a network partition.
Before forced removal, confirm power is disconnected or the machine is
otherwise fenced from storage and verify that the affected workload cannot
still write. With explicit recovery authorization, one option is:

```shell
kubectl taint node <node> node.kubernetes.io/out-of-service=nodeshutdown:NoExecute
```

Remove the taint after it returns and passes recovery checks (`kubectl taint node <node>
node.kubernetes.io/out-of-service-`). An alternative is to force-remove only the blocking pods:
`kubectl delete pod -n <ns> <pod> --grace-period=0 --force`. Never do either
for a node that may still be running: its workloads would run twice.

While only two nodes are up, also expect:

- kube-prometheus-stack syncs to hang on the node-exporter DaemonSet. Compare
  the active operation revision with the application revision. Check live
  resources and use a scoped sync where possible. Do not restart working
  exporters solely to clear an unhealthy offline node.
- Memory requests near 90%: media workloads (`freshlab-media-critical`) can
  preempt lower-priority pods. Argo CD runs at `freshlab-gitops-critical`.

## DNS and network management

The UniFi router answers every `*.kleinsorge.dev` name on the LAN with the
shared public gateway address, `192.168.1.228`, and intercepts port 53 queries
sent to public resolvers too. Public DNS sends `argocd`, `argocd-mcp` and
`workflows` to their dedicated gateways (`192.168.1.230` and `192.168.1.229`).
`system/argocd/templates/lan-routes.yaml` attaches those three hosts to the
shared gateway as well, so both answers reach a working route. Those routes
carry the ExternalDNS exclude annotation, so the public records keep pointing
at the dedicated gateways.

Test a route from a cluster host, such as the runner host, not only from a
workstation: `/etc/hosts` entries on a workstation can hide what the LAN
resolver returns. Check both the LAN resolver and a DNS-over-HTTPS resolver
before declaring a route healthy.

## Post-maintenance verification

After each action above, run `make smoke-test`, verify the latest monthly application restore
drills, and confirm the dashboard has no active Longhorn, SMART, temperature,
or link-speed alerts. Do not suppress an alert merely because a symptom has
cleared; record the cause and verification in the issue ledger.
