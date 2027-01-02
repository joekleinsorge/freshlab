# Freshlab metal provisioning

Freshlab nodes run Ubuntu Server 26.04 LTS on amd64. The inventory has three
k3s control-plane nodes (`metal1` through `metal3`), preserving the odd-sized
etcd quorum, and one worker, `metal0`, whose system disk is a SATA hard drive.

## Install Ubuntu

Install Ubuntu Server 26.04 LTS with these choices on each Dell OptiPlex:

- UEFI boot mode
- Minimal Ubuntu Server installation
- Guided use of the entire NVMe disk without disk encryption
- OpenSSH server enabled
- Hostname matching the inventory (`metal0`, `metal1`, `metal2`, or `metal3`)
- Initial administrator account named `lab`
- The existing `~/.ssh/id_ed25519.pub` key authorized for `lab`

Use DHCP reservations or static network configuration for the addresses in
`inventories/prod.yml`. After installation, verify the actual disk and network
interface names with:

```shell
lsblk
ip -br link
```

The Dell OptiPlex 3080 systems currently use `/dev/nvme0n1` and `enp2s0`. If a
machine differs, update its inventory entry before provisioning.

## Validate a newly installed node

The localhost preflight uses `uv` to create `metal/.venv` for the Kubernetes
modules used by the Cilium play. No shell activation is needed. If you skip
the standard cluster preflight, run `make preflight ANSIBLE_LIMIT=localhost`
from this directory first. A limit containing only remote hosts skips setup.

From this directory, validate connectivity, Ubuntu version, sudo access,
hardware sizing, interface name, and disk name:

```shell
make preflight ANSIBLE_LIMIT=metal2 ANSIBLE_EXTRA_ARGS=--ask-become-pass
```

The password prompt is for the `lab` account's sudo password. Passwordless sudo
can be configured separately, but is not required.

## Provision the cluster

Prepare or update Ubuntu hosts without installing or changing k3s:

```shell
make prepare ANSIBLE_LIMIT=metal2 ANSIBLE_EXTRA_ARGS=--ask-become-pass
```

With the documented passwordless sudo rule in place, omit
`ANSIBLE_EXTRA_ARGS`.

Run the complete provisioning workflow only when at least one existing
control-plane node is healthy:

```shell
make cluster ANSIBLE_EXTRA_ARGS=--ask-become-pass
```

To add a rebuilt worker while using a specific healthy control-plane node for
the cluster token, limit the run to both machines:

```shell
make cluster ANSIBLE_LIMIT=metal3,metal0 ANSIBLE_EXTRA_ARGS=--ask-become-pass
```

## Wake a powered-off node

`make prepare` arms Wake-on-LAN (magic packet) on each node's cluster interface,
and `mac_address` in `inventories/prod.yml` records where to send it. From a
machine on the same LAN, or through a running node:

```shell
make wake HOSTS=metal1
make wake HOSTS=metal0,metal1 WAKE_FROM=metal3
```

This only starts a node that is powered off. The hardware watchdog (`iTCO_wdt`,
loaded by `freshlab-watchdog-module.service`) depends on systemd missing a
watchdog keepalive to trigger a reset. On 2026-12-27 metal2 answered ping but
no TCP port, metal1 answered nothing, and neither reset in over an hour.
When the watchdog does not recover an unreachable node, power-cycle it locally.

## Recover the API after losing two voters

etcd needs two of the three voters. When two stay unreachable, the survivor's
etcd steps down, the API stops answering and kube-vip drops the VIP. If the
lost voters cannot be restarted, make the survivor a one-member etcd:

1. Check from the survivor that the other two do not answer
   (`ping`, port 2380) and that its own etcd logs `quorum is not active`.
   Confirm the survivor's last known term and commit index against the
   available evidence before using its local etcd state.
2. Stop k3s and copy the whole `/var/lib/rancher/k3s/server/db` to a dated
   folder beside it. Keep the newest snapshot in `db/snapshots` as well.
3. k3s refuses `--cluster-reset` while `server:` is set, so set that line in
   `/etc/rancher/k3s/config.yaml` aside, run `sudo k3s server --cluster-reset`
   until it exits saying membership has been reset, then restore the file
   exactly as Ansible wrote it.
4. Start k3s. Check `kubectl get --raw='/readyz?verbose'` on the node, then
   the VIP from a LAN client, and save a snapshot with
   `sudo k3s etcd-snapshot save --name post-reset`.

The reset records the other voters as removed members. When one boots, the
survivor answers its etcd with `removed member` and that etcd stops, so the two
returning voters cannot form a second cluster from their old data. That holds
only while they can reach the survivor: two returning voters cut off from it but
not from each other would elect a leader from their old data. k3s on a removed
voter fails until it rejoins.

## Rejoin a removed voter

On the returning node, with the API answering on the VIP:

```shell
sudo systemctl stop k3s
sudo mv /var/lib/rancher/k3s/server/db /var/lib/rancher/k3s/server/db.removed-$(date -u +%Y%m%dT%H%M%SZ)
sudo systemctl start k3s
```

k3s joins through `server:` as a new etcd member. Rejoin one node at a time and
wait for Ready and `readyz` passing before the next. Two members tolerate no
failure: the API stops if either one does. Retain the moved folder until the
node has run for a day and a new snapshot has been verified.

## Upgrade k3s

Set `k3s_version` in `roles/k3s/defaults/main.yml`, and keep
`operations_kubectl_version` in `roles/operations_runner/defaults/main.yml` on
the same minor. Then run `make cluster`. The k3s play uses `serial: 1`: each
node gets the new binary and is restarted in turn, following inventory order.
A node must report Ready on the new kubelet version before the next one starts,
and the first failure stops the rollout. Upgrade one Kubernetes minor at a time.

Do not reinstall or reinitialize multiple control-plane nodes at once. Preserve
at least two healthy etcd members, or a tested etcd snapshot, throughout a
rolling operating-system migration.

## Ubuntu host behavior

Provisioning installs the k3s, Longhorn, and NFS host dependencies; disables
swap and UFW; retains AppArmor; enables Ubuntu unattended security updates; and
leaves reboots to the cluster's coordinated reboot tooling.

On a node whose system disk is a hard drive, such as metal0, the weekly
`fstrim` runs at idle disk priority, sends at most two discards a second and
skips free extents under 1 MiB, and a run the node missed while it was down is
skipped instead of run at boot. A full trim of metal0 then takes about two
hours instead of keeping its disk busy. Before this, a boot-time trim kept
metal0's SATA hard drive busy with discards for 20 minutes and its pods could
not start. NVMe nodes keep Ubuntu's default trim.

The NAS share is configured as a non-blocking systemd automount. A NAS outage
therefore does not prevent a node from booting.
