#!/usr/bin/env python3
"""Read-only reliability checks beyond Kubernetes Ready/Longhorn healthy."""
import datetime as dt
import json
import os
from pathlib import Path
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[1]
POLICY = ROOT / "docs/operations/reliability-policy.json"


def timestamp(value):
    return dt.datetime.fromisoformat(value.replace("Z", "+00:00"))


def retained_head_parent(snapshot, volume, engines):
    """Recognize Longhorn 1.13's stale upgrade error on a retained head parent."""
    status = snapshot.get("status", {})
    if not (snapshot.get("metadata", {}).get("deletionTimestamp")
            and status.get("markRemoved")
            and status.get("children", {}).get("volume-head")):
        return False
    for engine in engines:
        spec, current = engine.get("spec", {}), engine.get("status", {})
        if spec.get("volumeName") != snapshot.get("spec", {}).get("volume"):
            continue
        image = spec.get("image")
        if (not image or image != volume.get("spec", {}).get("image")
                or image != volume.get("status", {}).get("currentImage")):
            continue
        expected = (f"snapshot deletion delayed: volume engine {engine['metadata']['name']} "
                    f"is upgrading from image  to {image}")
        parent = current.get("snapshots", {}).get(snapshot["metadata"]["name"], {})
        if (status.get("error") != expected or not parent.get("removed")
                or not parent.get("children", {}).get("volume-head")):
            continue
        # Longhorn deliberately retains a removed snapshot directly below the
        # live head, and this return path leaves an earlier upgrade error set:
        # longhorn-manager v1.13.0 controller/snapshot_controller.go:476-480.
        if current.get("currentState") == "running" and current.get("currentImage") == image:
            return volume.get("status", {}).get("robustness") == "healthy"
        if current.get("currentState") == "stopped":
            return volume.get("status", {}).get("state") == "detached"
    return False


def deletion_pending_until_attach(snapshot, volume, engines, now, max_age_hours):
    """Recognize a snapshot deletion Longhorn defers until a detached volume attaches.

    Backups take a short-lived snapshot of every protected volume, including
    those of apps scaled to zero. When the volume detaches, the deletion waits
    with the same "upgrading from image  to ..." message, because a stopped
    engine reports no running image. The next backup attaches the volume and
    finishes it, so a deletion older than the backup interval is still a fault.
    """
    deleting = snapshot.get("metadata", {}).get("deletionTimestamp")
    if not deleting or volume.get("status", {}).get("state") != "detached":
        return False
    try:
        if (now - timestamp(deleting)).total_seconds() > max_age_hours * 3600:
            return False
    except (TypeError, ValueError):
        return False
    image = volume.get("spec", {}).get("image")
    if not image or image != volume.get("status", {}).get("currentImage"):
        return False
    for engine in engines:
        spec, current = engine.get("spec", {}), engine.get("status", {})
        if spec.get("volumeName") != snapshot.get("spec", {}).get("volume"):
            continue
        expected = (f"snapshot deletion delayed: volume engine {engine['metadata']['name']} "
                    f"is upgrading from image  to {image}")
        if (spec.get("image") == image and current.get("currentState") == "stopped"
                and snapshot.get("status", {}).get("error") == expected):
            return True
    return False


def assess_volume_health(state, policy):
    failures = []
    preserved = set()
    claims = {(p["metadata"]["namespace"], p["metadata"]["name"]): p for p in state["pvc"]}
    volumes = {v["metadata"]["name"]: v for v in state["volumes.longhorn.io"]}
    mounted_or_pending = {
        (pod["metadata"]["namespace"], mount["persistentVolumeClaim"]["claimName"])
        for pod in state.get("pods", []) if pod.get("status", {}).get("phase") not in ("Failed", "Succeeded")
        for mount in pod["spec"].get("volumes", []) if "persistentVolumeClaim" in mount
    }
    for item in policy.get("preserved_offline_claims", []):
        key = (item["namespace"], item["pvc"])
        claim = claims.get(key, {})
        volume_id = claim.get("spec", {}).get("volumeName")
        volume = volumes.get(volume_id, {})
        label = "/".join(key)
        status = volume.get("status", {})
        if claim.get("status", {}).get("phase") != "Bound" or not volume:
            failures.append(f"Preserved PVC {label}: bound Longhorn volume is missing")
        elif (key in mounted_or_pending or volume.get("spec", {}).get("nodeID")
              or status.get("currentNodeID") or status.get("state") != "detached"):
            failures.append(f"Preserved PVC {label}: now in use; return it to the active storage policy")
        else:
            preserved.add(volume_id)
    for name, volume in volumes.items():
        status = volume.get("status", {})
        if name not in preserved and (status.get("robustness") == "faulted"
                or (status.get("state") != "detached" and status.get("robustness") != "healthy")):
            claim = status.get("kubernetesStatus", {})
            label = "/".join(filter(None, (claim.get("namespace"), claim.get("pvcName")))) or name
            failures.append(f"Longhorn volume {label}: {status.get('state')} and {status.get('robustness')}")
    return failures


def assess_vote_only_nodes(state, policy):
    """A vote-only node keeps its etcd vote but runs no apps and holds no Longhorn copy (ADR 0004)."""
    failures = []
    nodes = {n["metadata"]["name"]: n for n in state["nodes"]}
    volumes = {v["metadata"]["name"]: v for v in state["volumes.longhorn.io"]}
    for name in policy.get("vote_only_nodes", []):
        if not nodes.get(name, {}).get("spec", {}).get("unschedulable"):
            failures.append(f"Node {name} is vote-only but accepts new pods; cordon it")
        copies = sorted(
            "/".join(filter(None, (claim.get("namespace"), claim.get("pvcName")))) or r["spec"].get("volumeName", "")
            for r in state["replicas.longhorn.io"] if r["spec"].get("nodeID") == name
            for claim in [volumes.get(r["spec"].get("volumeName"), {}).get("status", {}).get("kubernetesStatus", {})])
        if copies:
            failures.append(f"Node {name} is vote-only but holds Longhorn copies: {', '.join(copies)}")
        # DaemonSet agents, static control-plane pods (owned by their Node) and
        # Longhorn's per-node instance manager belong on every member.
        apps = sorted(
            f"{p['metadata']['namespace']}/{p['metadata']['name']}" for p in state.get("pods", [])
            if p["spec"].get("nodeName") == name
            and p.get("status", {}).get("phase") not in ("Succeeded", "Failed")
            and not any(o.get("kind") in ("DaemonSet", "Node", "InstanceManager")
                        for o in p["metadata"].get("ownerReferences", [])))
        if apps:
            failures.append(f"Node {name} is vote-only but runs pods: {', '.join(apps)}")
    return failures


def replica_failures(item, claims, volumes, replicas):
    """Return the claim's Longhorn volume name and its replica-policy failures."""
    label = f"{item['namespace']}/{item['pvc']}"
    claim = claims.get((item["namespace"], item["pvc"]))
    if not claim or claim.get("status", {}).get("phase") != "Bound":
        return None, [f"Required PVC {label} is missing or unbound"]
    volume_name = claim.get("spec", {}).get("volumeName")
    failures = []
    minimum = item["min_replicas"]
    if volumes.get(volume_name, {}).get("spec", {}).get("numberOfReplicas", 0) < minimum:
        failures.append(f"PVC {label}: configured replicas below policy minimum {minimum}")
    replica_nodes = {
        r["spec"].get("nodeID") for r in replicas
        if r["spec"].get("volumeName") == volume_name
        and r["spec"].get("healthyAt") and not r["spec"].get("failedAt")
        and r["spec"].get("nodeID")
    }
    if len(replica_nodes) < minimum:
        failures.append(f"PVC {label}: only {len(replica_nodes)} independent healthy replica(s), need {minimum}")
    return volume_name, failures


def assess(state, policy, now):
    failures = []
    nodes = {n["metadata"]["name"]: n for n in state["nodes"]}
    for name in policy["expected_nodes"]:
        conditions = {c["type"]: c["status"] for c in nodes.get(name, {}).get("status", {}).get("conditions", [])}
        if conditions.get("Ready") != "True":
            failures.append(f"Node {name} is missing or not Ready")
        for pressure in ("DiskPressure", "MemoryPressure", "PIDPressure"):
            if conditions.get(pressure) != "False":
                failures.append(f"Node {name}: {pressure}={conditions.get(pressure, 'missing')}")
    claims = {(p["metadata"]["namespace"], p["metadata"]["name"]): p for p in state["pvc"]}
    volumes = {v["metadata"]["name"]: v for v in state["volumes.longhorn.io"]}
    sources = {(s["metadata"]["namespace"], s["metadata"]["name"]): s for s in state["replicationsources.volsync.backube"]}
    replicas = state["replicas.longhorn.io"]
    for item in policy.get("replica_only_volumes", []):
        failures += replica_failures(item, claims, volumes, replicas)[1]
    required_volumes = {}
    for item in policy["volumes"]:
        label = f"{item['namespace']}/{item['pvc']}"
        volume_name, problems = replica_failures(item, claims, volumes, replicas)
        failures += problems
        if volume_name is None:
            continue
        required_volumes[volume_name] = item["max_backup_age_hours"]
        source = sources.get((item["namespace"], item["backup_source"]))
        if not source:
            failures.append(f"PVC {label}: required backup source is missing")
            continue
        if source["spec"].get("sourcePVC") != item["pvc"]:
            failures.append(f"PVC {label}: backup points at another PVC")
        if source["spec"].get("paused", False):
            failures.append(f"PVC {label}: backups are paused")
        status = source.get("status", {})
        trigger = source["spec"].get("trigger", {})
        if (trigger.get("manual") and trigger.get("schedule")
                and status.get("lastManualSync") == trigger["manual"]):
            failures.append(f"PVC {label}: completed manual trigger blocks scheduled backups")
        last = status.get("lastSyncTime")
        try:
            age = (now - timestamp(last)).total_seconds() if last else float("inf")
        except (TypeError, ValueError):
            age = float("inf")
        if age < -300 or age > item["max_backup_age_hours"] * 3600:
            failures.append(f"PVC {label}: backup is missing, stale, or has an invalid future timestamp")
        result = status.get("latestMoverStatus", {}).get("result")
        if result and result != "Successful":
            failures.append(f"PVC {label}: latest backup result is {result}")
    for snapshot in state["snapshots.longhorn.io"]:
        error = snapshot.get("status", {}).get("error")
        volume_name = snapshot.get("spec", {}).get("volume")
        active = volumes.get(volume_name, {}).get("status", {}).get("state") == "attached"
        volume = volumes.get(volume_name, {})
        if (error and (active or volume_name in required_volumes)
                and not retained_head_parent(snapshot, volume, state["engines.longhorn.io"])
                and not (volume_name in required_volumes and deletion_pending_until_attach(
                    snapshot, volume, state["engines.longhorn.io"], now, required_volumes[volume_name]))):
            failures.append(f"Snapshot {snapshot['metadata']['name']}: {error}")
    for engine in state["engines.longhorn.io"]:
        for purge in (engine.get("status", {}).get("purgeStatus") or {}).values():
            if purge.get("error"):
                failures.append(f"Engine {engine['metadata']['name']}: snapshot purge failed: {purge['error']}")
    return failures


def collect(include_pods=False):
    state = {}
    resources = ("nodes", "pvc", "volumes.longhorn.io", "replicas.longhorn.io",
                 "replicationsources.volsync.backube", "snapshots.longhorn.io", "engines.longhorn.io")
    if include_pods:
        resources += ("pods",)
    for resource in resources:
        command = ["kubectl", "--request-timeout=15s", "get", resource, "-A", "-o", "json"]
        result = subprocess.run(command, text=True, capture_output=True, timeout=20, check=True)
        state[resource] = json.loads(result.stdout)["items"]
    return state


def main():
    os.environ.setdefault("KUBECONFIG", str(ROOT / "metal/kubeconfig.yaml"))
    try:
        policy = json.loads(Path(os.getenv("FRESHLAB_HEALTH_POLICY", str(POLICY))).read_text())
        state = collect(include_pods=bool(policy.get("preserved_offline_claims") or policy.get("vote_only_nodes")))
        failures = assess(state, policy, dt.datetime.now(dt.timezone.utc))
        failures += assess_volume_health(state, policy)
        failures += assess_vote_only_nodes(state, policy)
    except (OSError, ValueError, KeyError, subprocess.SubprocessError) as error:
        print(f"Reliability checks could not complete: {error}", file=sys.stderr)
        return 1
    if failures:
        print("Reliability policy failures:\n" + "\n".join(f" - {f}" for f in failures), file=sys.stderr)
        return 1
    print("Node pressure, Longhorn health, replica policy, backup freshness, snapshot and vote-only node checks passed.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
