# Media automation stack

Freshlab now includes the optional Plex automation services under `apps/`:
Prowlarr, FlareSolverr, Sonarr, Radarr, qBittorrent, Seerr,
Tautulli, Autobrr, and Recyclarr.

The *arr workloads and qBittorrent share `192.168.1.208:/volume1/Media` (as
`/data` and `/downloads`, respectively). Adjust that export or the mount paths
before syncing if the media layout differs, and configure the *arr
download/import paths accordingly.

Before enabling qBittorrent, create its PIA OpenVPN credentials in the
`qbittorrent` namespace. The namespace is intentionally marked privileged
because Gluetun needs `NET_ADMIN` and `/dev/net/tun`:

```sh
kubectl -n qbittorrent create secret generic qbittorrent-secrets \
  --from-literal=PIA_OPENVPN_USERNAME='replace-me' \
  --from-literal=PIA_OPENVPN_PASSWORD='replace-me'
```

Gluetun uses PIA's native OpenVPN integration here; PIA WireGuard requires a
custom generated configuration and is not used by this manifest. Replace the
placeholders with a SOPS-managed Secret before committing a production
configuration. Configure the *arr API keys in a Secret named
`recyclarr-secrets` with `SONARR_API_KEY` and `RADARR_API_KEY`.

After the pods are healthy, configure the applications using these internal
service addresses:

- Sonarr: `http://sonarr.sonarr.svc.cluster.local:8989`
- Radarr: `http://radarr.radarr.svc.cluster.local:7878`
- Prowlarr: `http://prowlarr.prowlarr.svc.cluster.local:9696`
- qBittorrent: `http://qbittorrent.qbittorrent.svc.cluster.local:8080`
- Plex: `http://plex.plex.svc.cluster.local:32400`
- Jellyfin: `http://jellyfin.jellyfin.svc.cluster.local:8096`

## Jellyfin

Jellyfin serves Plex's libraries from the same NAS share, mounted read-only.
See [apps/jellyfin/README.md](../apps/jellyfin/README.md) for its setup,
sizing and restore steps.

## Sign-in

Radarr, Sonarr and Prowlarr use `AUTH__METHOD=External` and qBittorrent's
web UI accepts the home and cluster networks without a login (an init script sets
it in its config file). Autobrr runs with its login disabled for requests from
the pod network. Seerr keeps its own login: it stores that setting in its database,
which Git does not manage. To turn an app off, set `replicas` to `0` and mark its
`appRoutes` entry `paused` in `system/istio-system/values.yaml`.

## Autobrr

Autobrr's gateway policy denies requests from outside the household network.
Its ingress policy admits the shared gateway on the application port and keeps
node health probes separate. The application also checks the immediate peer
against its configured CIDR; gateway and network policies do not replace that
check. When the gateway's pod addresses fall outside that CIDR, the household
link returns 403 even if the TCP readiness probe succeeds.

Autobrr runs as UID/GID 65532 with a read-only root filesystem. The pod's
`fsGroup` gives it read/write access to `/config`, including files left by the
previous root container. It changes group ownership and permissions, not the
file owner or the claim. After Argo CD syncs, check rollout readiness and confirm
the saved Autobrr configuration is present. If startup fails with config
permission errors, return to zero replicas and inspect the PVC and backup before
changing permissions or restoring data. Do not delete the claim.
