# Jellyfin on Freshlab

Jellyfin runs at `https://jellyfin.kleinsorge.dev` beside Plex and serves the same libraries. It mounts Plex's NAS share, `192.168.1.208:/volume1/Media`, read-only at `/media`. Plex is unchanged and remains the primary media server.

| Jellyfin library | Type | Folder | Plex section |
| --- | --- | --- | --- |
| Movies | movies | `/media/Movies` | Movies |
| TV Shows | tvshows | `/media/TVShows` | TV Shows |
| Music Videos | musicvideos | `/media/MusicVideos` | Music Videos |
| Stand Up | homevideos | `/media/StandUp` | Stand Up |
| Shorts | movies | `/media/Shorts` | Shorts |
| MoviesSongs | movies | `/media/MovieSongs` | MoviesSongs |

Plex's Music Videos and Stand Up sections use no online metadata, so they map to Jellyfin types that need no movie match. Real-time monitoring is off because the NAS share is mounted over NFS. The scheduled library scan picks up new files instead. Trickplay and chapter images are off to spare the cluster's CPU and memory.

Transcoding uses VA-API on the Intel GPU slot the pod is allocated (`gpu.intel.com/i915`), as Plex does.

## Sizing

The pod requests 256Mi of memory and 100m CPU, with limits of 1536Mi and two CPUs. When it was added, the nodes had under 720Mi of memory request headroom each, before the planned RAM upgrade. The request fits any node. Jellyfin's working set exceeds its request during library scans. Because its usage is furthest above its request, the kubelet evicts it, or the kernel OOM-kills it, before other apps under memory pressure. After the RAM upgrade, raise the request to Jellyfin's measured working set.

`JELLYFIN_FFmpeg__probesize` caps ffprobe's probe size at 100M. With Jellyfin's 1G default, a single probe of a file whose subtitle streams start late buffered about 950Mi, and the first full library scan was OOM-killed at the 1536Mi limit. Raise the cap only together with the memory limit.

The Deployment uses the `Recreate` strategy and has no PodDisruptionBudget, so node drains are not blocked by it.

## First setup and rebuilds

`scripts/jellyfin-setup` completes the first-run wizard, adds the six libraries, enables GPU transcoding and starts a library scan. It reads the admin password from the `jellyfin-admin` Secret, which comes from `freshlab-secrets/jellyfin-admin.sops.yaml`. It is safe to re-run: the wizard step runs only while the wizard is open, and only missing libraries are added.

```shell
./scripts/jellyfin-setup
```

Until the script has run, anyone on the home network who opens the site can create the first admin account. Run it as soon as the first rollout is Ready, and again after rebuilding from an empty claim.

Sign in as `admin` with the password from:

```shell
make jellyfin-password
```

## Restore

VolSync backs up `jellyfin-config` every six hours to the restic REST server. The restic Secret is `jellyfin-config-volsync-restic` in the `jellyfin` namespace. Restore with the shared workflow from `docs/operations/backups.md`, which always creates a new claim:

```shell
make restore \
  NAMESPACE=jellyfin \
  SOURCE_PVC=jellyfin-config \
  RESTORE_PVC=<new claim> \
  CAPACITY=10Gi
```

Scale `jellyfin` to zero, point the Deployment at the restored claim, and check users and libraries before deleting the old claim. Losing the claim without a backup loses users, watch history and settings. The library itself can be rebuilt by running the setup script and a new scan.

## Roll back

Restore the previous image digest in `deployment.yaml` from Git and let Argo CD reconcile. Jellyfin migrates its database on upgrade, so rolling back across a version that changed the database needs a restore from a backup taken before the upgrade.
