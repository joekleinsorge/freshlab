"""Read Freshlab workload, storage and backup inventory. No Kubernetes mutations."""
import argparse
from collections import Counter
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import runpy
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[1]
OPS = ROOT / "docs/operations"
LEDGER = OPS / "freshlab-incidents.local.json"
capacity = runpy.run_path(str(ROOT / "scripts/check-failure-capacity.py"))
quantity = capacity["quantity"]


def now():
    return datetime.now(timezone.utc).isoformat(timespec="seconds")


def kubectl(*args):
    return subprocess.check_output(["kubectl", "--request-timeout=20s", *args],
                                   timeout=30, text=True)


def items(resource):
    return json.loads(kubectl("get", resource, "-A", "-o", "json"))["items"]


def key(obj):
    meta = obj["metadata"]
    return meta.get("namespace", "") + "/" + meta["name"]


def conditions(obj):
    return {c["type"]: c["status"] for c in obj.get("status", {}).get("conditions", [])}


def controller(obj):
    ref = next((r for r in obj["metadata"].get("ownerReferences", []) if r.get("controller")), None)
    return ref["kind"] + "/" + ref["name"] if ref else None


def usage(metric):
    if metric is None:
        return None
    containers = metric["containers"]
    return dict(at=metric["timestamp"], window=metric.get("window"),
                cpu_m=round(float(1000 * sum(quantity(c["usage"]["cpu"]) for c in containers)), 2),
                memory_mib=round(float(sum(quantity(c["usage"]["memory"]) for c in containers) / 2**20), 2))


def pod_row(pod, metric, replicasets):
    spec, status = pod["spec"], pod.get("status", {})
    req = capacity["requests"](pod)
    owner = controller(pod)
    if owner and owner.startswith("ReplicaSet/"):
        owner = replicasets.get(pod["metadata"]["namespace"] + "/" + owner.split("/")[1]) or owner
    return dict(owner=owner, node=spec.get("nodeName"), phase=status.get("phase"),
                ready=conditions(pod).get("Ready"), terminating=bool(pod["metadata"].get("deletionTimestamp")),
                priority=spec.get("priorityClassName"), cpu_request_m=float(req["cpu"] * 1000),
                memory_request_mib=float(req["memory"] / 2**20), usage=usage(metric),
                claims=[v["persistentVolumeClaim"]["claimName"] for v in spec.get("volumes", [])
                        if "persistentVolumeClaim" in v],
                restarts=sum(c["restartCount"] for c in status.get("containerStatuses", [])))


def volume_rows(volumes, replicas, engines):
    records = {}
    for volume in volumes:
        name = volume["metadata"]["name"]
        spec, status = volume["spec"], volume["status"]
        records[name] = dict(state=status.get("state"), robustness=status.get("robustness"),
                             desired=spec["numberOfReplicas"], replicas=[], rw_nodes=[],
                             last_backup=status.get("lastBackupAt") or None)
    rw = set()
    for engine in engines:
        status = engine.get("status", {})
        if status.get("currentState") == "running":
            rw.update((engine["spec"]["volumeName"], name)
                      for name, mode in (status.get("replicaModeMap") or {}).items() if mode == "RW")
    for r in replicas:
        spec = r["spec"]
        volume = spec["volumeName"]
        if volume not in records:
            continue
        node = spec.get("nodeID")
        state = r.get("status", {}).get("currentState")
        healthy = bool(spec.get("healthyAt") and not spec.get("failedAt"))
        row = records[volume]
        row["replicas"].append(dict(node=node, state=state, healthy_at=spec.get("healthyAt"),
                                    failed_at=spec.get("failedAt")))
        if (healthy and state == "running" and (volume, r["metadata"]["name"]) in rw
                and node and node not in row["rw_nodes"]):
            row["rw_nodes"].append(node)
    return records


def backup_row(source):
    spec, status = source["spec"], source.get("status", {})
    trigger = spec.get("trigger", {})
    return dict(claim=spec.get("sourcePVC"), paused=spec.get("paused", False),
                schedule=trigger.get("schedule"), manual_override=bool(trigger.get("manual")),
                last_sync=status.get("lastSyncTime"), next_sync=status.get("nextSyncTime"),
                result=(status.get("latestMoverStatus") or {}).get("result"))


def collect():
    context = kubectl("config", "current-context").strip()
    if context != "freshlab":
        raise SystemExit(f"Unexpected Kubernetes context {context!r}")
    data = dict(context=context, started_at=now())
    nodes = items("nodes")
    policy = json.loads((OPS / "reliability-policy.json").read_text())
    if not set(n["metadata"]["name"] for n in nodes).intersection(policy["expected_nodes"]):
        raise SystemExit("No Freshlab nodes recognized")
    data["nodes"] = {n["metadata"]["name"]: dict(conditions=conditions(n),
                     allocatable={k: n["status"]["allocatable"][k] for k in ("cpu", "memory")})
                     for n in nodes}
    data["api_ready"] = kubectl("get", "--raw=/readyz").strip() == "ok"
    data["controllers"] = {}
    for kind in ("deployments", "statefulsets", "daemonsets", "rollouts.argoproj.io", "cronjobs", "jobs"):
        for obj in items(kind):
            spec, st = obj["spec"], obj.get("status", {})
            if kind == "jobs" and st.get("completionTime"):
                continue
            data["controllers"][kind + "/" + key(obj)] = dict(
                desired=spec.get("replicas", st.get("desiredNumberScheduled")),
                ready=st.get("readyReplicas", st.get("numberReady", st.get("ready"))),
                active=st.get("active") if kind == "jobs" else None,
                schedule=spec.get("schedule"), suspended=spec.get("suspend"))
    rs = {key(r): controller(r) for r in items("replicasets")}
    try:
        metrics = {key(m): m for m in items("pods.metrics.k8s.io")}
        data["metrics_available"] = True
    except subprocess.SubprocessError:
        metrics = {}
        data["metrics_available"] = False
    data["pods"] = {key(p): pod_row(p, metrics.get(key(p)), rs) for p in items("pods")
                    if p.get("status", {}).get("phase") not in ("Succeeded", "Failed")}
    data["volumes"] = volume_rows(items("volumes.longhorn.io"), items("replicas.longhorn.io"),
                                   items("engines.longhorn.io"))
    data["backups"] = {key(s): backup_row(s) for s in items("replicationsources.volsync.backube")}
    data["pvs"] = {v["metadata"]["name"]: dict(phase=v["status"]["phase"],
                   reclaim=v["spec"].get("persistentVolumeReclaimPolicy"), nfs="nfs" in v["spec"],
                   capacity=v["spec"]["capacity"]["storage"]) for v in items("pv")}
    required = {v["namespace"] + "/" + v["pvc"]: v for v in policy["volumes"]}
    data["claims"] = {}
    for claim in items("pvc"):
        name = key(claim)
        spec = claim["spec"]
        data["claims"][name] = dict(pv=spec.get("volumeName"), phase=claim["status"]["phase"],
            storage_class=spec.get("storageClassName"), policy=required.get(name),
            sources=[k for k, b in data["backups"].items()
                     if k.split("/")[0] == name.split("/")[0] and b["claim"] == claim["metadata"]["name"]])
    data["argo"] = {key(a): {field: a.get("status", {}).get(field, {}).get("status")
                            for field in ("health", "sync")} for a in items("applications.argoproj.io")}
    data["drills"] = {key(w): {k: w.get("status", {}).get(k) for k in ("phase", "startedAt", "finishedAt")}
                      for w in items("workflows.argoproj.io") if "restore-drill" in key(w)}
    data["ended_at"] = now()
    return data


def record(path, data):
    # Keep the original dated snapshot and manual incident narrative intact.
    ledger = json.loads(path.read_text()) if path.exists() else {"schema_version": 1, "timeline": []}
    if ledger.get("schema_version") != 1:
        raise ValueError("Unrecognized ledger schema")
    ledger["latest_audit"] = data
    history = ledger.setdefault("audit_history", [])
    history.append(dict(at=data["ended_at"], ready=[name for name, n in data["nodes"].items()
                    if n["conditions"].get("Ready") == "True"],
                    volumes=Counter(v["robustness"] for v in data["volumes"].values())))
    ledger["audit_history"] = history[-100:]
    with tempfile.NamedTemporaryFile(dir=path.parent, mode="w", delete=False) as tmp:
        try:
            json.dump(ledger, tmp, indent=2, ensure_ascii=False, allow_nan=False)
            tmp.write("\n")
            tmp.flush()
            os.fsync(tmp.fileno())
            os.replace(tmp.name, path)
        finally:
            Path(tmp.name).unlink(missing_ok=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--record", action="store_true", help="Refresh latest_audit in the local ignored ledger")
    args = parser.parse_args()
    result = collect()
    if args.record:
        subprocess.run(["git", "check-ignore", "-q", str(LEDGER)], cwd=ROOT, check=True)
        record(LEDGER, result)
    print(json.dumps({k: len(result[k]) for k in ("controllers", "pods", "claims", "pvs", "backups", "volumes")}))
    print("Ready:", {k: v["conditions"].get("Ready") for k, v in result["nodes"].items()})
    print("Longhorn:", dict(Counter(v["robustness"] for v in result["volumes"].values())))
    print("Pod usage samples:", sum(p["usage"] is not None for p in result["pods"].values()))
