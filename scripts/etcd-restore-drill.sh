#!/usr/bin/env bash
set -euo pipefail
# Called only by metal/etcd-restore-drill.yml on a disposable Linux VM.
work="${1:?protected working directory}"
expected_version="${2:?matching k3s version}"
[[ "$(readlink /proc/self/ns/net)" != "$(readlink /proc/1/ns/net)" ]] || {
  echo 'Refusing to restore outside a private network namespace.' >&2; exit 1;
}
[[ ! -e /var/lib/rancher/k3s && ! -e /etc/rancher/k3s ]] || {
  echo 'Refusing to run on a configured k3s host.' >&2; exit 1;
}
[[ "$work" == /var/tmp/freshlab-etcd-drill.* && -d "$work" && ! -L "$work" ]] || exit 1
k3s --version | head -1 | grep -F " $expected_version " >/dev/null
ip link set lo up
args=(server --config /dev/null --data-dir "$work/data" --token-file "$work/server-token"
      --disable-agent --disable-scheduler --disable-controller-manager --disable-cloud-controller
      --disable-network-policy --disable-kube-proxy --flannel-backend none
      --bind-address 127.0.0.1 --advertise-address 127.0.0.1 --https-listen-port 16443
      --write-kubeconfig "$work/kubeconfig" --etcd-disable-snapshots
      --disable "coredns,traefik,local-storage,metrics-server,servicelb")
# No inherited K3S_URL/config can join or modify the original cluster.
env -i PATH="$PATH" k3s "${args[@]}" --cluster-reset \
  --cluster-reset-restore-path "$work/snapshot" > "$work/reset.log" 2>&1
env -i PATH="$PATH" k3s "${args[@]}" --cluster-init > "$work/server.log" 2>&1 &
server_pid=$!
trap 'kill -TERM "$server_pid" 2>/dev/null || true; wait "$server_pid" || true' EXIT
ready=false
for _ in {1..180}; do
  kill -0 "$server_pid" || exit 1
  if env -i PATH="$PATH" k3s kubectl --kubeconfig "$work/kubeconfig" \
    --request-timeout=5s get --raw=/readyz >/dev/null 2>&1; then ready=true; break; fi
  sleep 2
done
[[ "$ready" == true ]] || { echo 'Isolated restored API did not become ready.' >&2; exit 1; }
# An empty newly initialized datastore cannot pass this check.
applications="$(env -i PATH="$PATH" k3s kubectl --kubeconfig "$work/kubeconfig" \
  --request-timeout=15s -n argocd get applications.argoproj.io -o name | wc -l)"
((applications > 0)) || { echo 'Snapshot did not restore Argo CD applications.' >&2; exit 1; }
echo "Isolated etcd restore and API readiness passed; restored Argo applications: $applications"
