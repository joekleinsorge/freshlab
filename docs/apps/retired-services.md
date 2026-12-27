# Retired services

## Removed

Mealie, KitchenOwl, Grocy, Omni Tools (`tools`), Flask Cache (`flask`), NGINX Web
(`nginx`, `web.kleinsorge.dev`), PairDrop, and Seafile have been removed from
GitOps entirely: application directories, routes, namespace declarations,
NetworkPolicy/Pod Security entries, VolSync sources, NAS backup namespaces,
blackbox targets, Hajimari links, and SOPS secrets are gone.

The root ApplicationSet sets `preserveResourcesOnDeletion: true`, so deleting an
application directory removes the Argo CD Application but leaves its live
resources in place. After removing an application from Git, delete its namespace
by hand once the Application is gone:

```bash
kubectl get applications -n argocd   # confirm the Application no longer exists
kubectl delete namespace <name>
```

Deleting a namespace deletes its PVCs and, with the `longhorn` StorageClass's
`Delete` reclaim policy, the underlying volume data. Restic repositories on the
NAS (`/volume1/kube`) are not removed automatically.

## Removed 2026-12-01

FreshRSS and Uptime Kuma (including their retained PVCs, VolSync sources, and
SOPS secrets), Tetragon, the OpenTelemetry operator/collectors, and Kiali were
removed to simplify the platform. Istio no longer exports traces. The same
manual namespace deletion applies after Argo CD drops their Applications.
Tempo was removed then and restored on 2026-12-26 as a single, disposable trace
store behind Alloy; see [Tracing](../gitops-operations.md#tracing).
