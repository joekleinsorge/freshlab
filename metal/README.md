# Freshlab metal provisioning

Freshlab nodes run Ubuntu Server 26.04 LTS on amd64. The active inventory has
three k3s control-plane nodes (`metal1` through `metal3`), preserving the
odd-sized etcd quorum. The unavailable worker (`metal0`) stays out of active
provisioning. Worker examples below require restoring its inventory entry after
it passes the [rejoin checks](../docs/operations/resilience.md#hardware).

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

This only starts a node that is powered off. A hung node is reset by the
hardware watchdog (`iTCO_wdt`, loaded by `freshlab-watchdog-module.service`).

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

The NAS share is configured as a non-blocking systemd automount. A NAS outage
therefore does not prevent a node from booting.
