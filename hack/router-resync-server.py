#!/usr/bin/env python3
"""Run the complete resync suite autonomously inside a Kubernetes Job."""

import datetime
import hashlib
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import time


def save(path, value):
    """Atomically persist progress on the results PVC."""
    temporary = path.with_suffix(".new")
    temporary.write_text(json.dumps(value, indent=2) + "\n")
    temporary.replace(path)
    if path.name == "server-state.json":
        print(json.dumps({key: value.get(key) for key in ("status", "stage", "updated", "finished", "error")}), flush=True)


def now():
    """Return a timestamp for suite wall time."""
    return datetime.datetime.now(datetime.timezone.utc).isoformat()


def kubeconfig():
    """Use the pod's rotating service-account token without copying its value."""
    account = "/var/run/secrets/kubernetes.io/serviceaccount/"
    return {"apiVersion": "v1", "kind": "Config", "current-context": "admin",
            "clusters": [{"name": "in-cluster", "cluster": {"server": "https://kubernetes.default.svc",
                         "certificate-authority": account + "ca.crt"}}],
            "users": [{"name": "job", "user": {"tokenFile": account + "token"}}],
            "contexts": [{"name": "admin", "context": {"cluster": "in-cluster", "user": "job"}}]}


def checks(root, expected):
    """Require completed observed groups, admission and unchanged router identity."""
    config = json.loads((root / "run.json").read_text())
    summary = json.loads((root / "summary.json").read_text())
    for arm in config["arms"]:
        directory = root / arm["name"]
        coverage = json.loads((directory / "coverage.json").read_text())
        if not coverage.get("completed") or len(coverage["route_resyncs"]) < config["cycles"]:
            raise RuntimeError("incomplete observed refresh coverage")
        start = json.loads((directory / "pod-start.json").read_text())
        end = json.loads((directory / "pod-end.json").read_text())
        if start["metadata"]["uid"] != end["metadata"]["uid"] or any(
                c.get("restartCount", 0) for c in end["status"]["containerStatuses"]):
            raise RuntimeError("router identity changed")
        execution = json.loads((directory / "execution.json").read_text())
        if execution["observer"]["router_binary_sha256"] != expected[arm["name"]]["router_binary_sha256"]:
            raise RuntimeError("router executable does not match original image")
    return summary


def resume_command(source, destination, stage, images):
    """Resume only a failed server coordinator's matching unfinished comparison."""
    source = Path(source)
    previous = json.loads((source.parent / "server-state.json").read_text())
    config = json.loads((source / "run.json").read_text())
    if previous.get("status") != "failed":
        raise RuntimeError("refusing resume while the previous server coordinator is not failed")
    if not config.get("cluster_observer") or any(config.get(key) != stage[key] for key in ("mode", "count", "resync_seconds")):
        raise RuntimeError("resume source does not match the server comparison plan")
    if any(arm["image"] != images[arm["name"]]["reference"] for arm in config["arms"]):
        raise RuntimeError("resume source images differ from the server comparison plan")
    return [sys.executable, "-u", str(Path(__file__).with_name("router-resync-test.py")),
            "resume", "--context", "admin", "--reuse-quiet-window", "--from-results", str(source),
            "--results-dir", str(destination)]


def predecessor_complete(job, expected):
    """Require the exact owned predecessor to succeed before another router starts."""
    if job["metadata"]["uid"] != expected["uid"] or job["metadata"].get("labels", {}).get(
            "router-resync-controller") != expected["namespace"]:
        raise RuntimeError("preceding Job identity or ownership changed")
    conditions = job.get("status", {}).get("conditions", [])
    if any(c["type"] == "Failed" and c["status"] == "True" for c in conditions):
        raise RuntimeError("preceding test Job failed; no subsequent router will be started")
    return any(c["type"] == "Complete" and c["status"] == "True" for c in conditions)


def stage_options(stage):
    """Keep each workload's interval, cycle count and observation timings explicit."""
    defaults = {"cycles": 3, "sample_seconds": 1, "settle_seconds": 15, "tail_seconds": 10,
                "probe_interval": 1, "probe_timeout": 30, "startup_timeout": 1800, "apply_workers": 12}
    options = []
    for name, default in defaults.items():
        value = stage.get(name, default)
        if not isinstance(value, int) or isinstance(value, bool) or value < 0 or (value == 0 and name != "probe_interval"):
            raise RuntimeError("invalid positive stage timing/count: " + name)
        options += ["--" + name.replace("_", "-"), str(value)]
    return options


def probe_flags(stage):
    """Allow unchanged-workload metric profiles to disable scheduled mutations."""
    enabled = stage.get("probe_at_resync", True)
    if not isinstance(enabled, bool):
        raise RuntimeError("probe_at_resync must be boolean")
    return ["--probe-at-resync"] if enabled else []


def main():
    """Drive setup, collection, probes and cleanup without an external controller."""
    os.umask(0o077)
    root = Path(os.environ.get("RESYNC_RESULTS", "/results"))
    root.mkdir(parents=True, exist_ok=True)
    plan = json.loads(Path("/plan/plan.json").read_text())
    state_file = root / "server-state.json"
    if state_file.exists():
        raise RuntimeError("results already have a coordinator; refusing duplicate run")
    started = now()
    state = {"started": started, "location": "Kubernetes Job", "runner_hostname": socket.gethostname(),
             "runner_node": os.environ.get("RUNNER_NODE"), "status": "starting", "completed_stages": []}
    save(state_file, state)
    save(root / "plan.json", plan)
    account_config = root / "serviceaccount-kubeconfig.json"
    save(account_config, kubeconfig())
    os.environ["KUBECONFIG"] = str(account_config)
    os.environ["RESYNC_CERT_GENERATOR"] = "/usr/local/bin/resync-agent"
    os.environ["RESYNC_REQUIRE_DIRECT"] = "1"
    # Pod networking must never inherit an off-cluster HTTP proxy.
    for name in ("HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"):
        os.environ.pop(name, None)
    oc = ["oc", "--context", "admin", "--request-timeout=30s"]
    try:
        version = json.loads(subprocess.check_output(oc + ["get", "clusterversion", "version", "-o", "json"]))
        if version["spec"]["clusterID"] != plan["cluster_id"]:
            raise RuntimeError("Job is on the wrong cluster")
        if plan.get("wait_for_job"):
            expected = plan["wait_for_job"]
            state.update(status="waiting_for_previous_job", predecessor=expected, updated=now())
            save(state_file, state)
            deadline = time.monotonic() + 7200
            while True:
                previous = json.loads(subprocess.check_output(oc + ["get", "job", expected["name"],
                                                            "-n", expected["namespace"], "-o", "json"]))
                if predecessor_complete(previous, expected):
                    break
                if time.monotonic() >= deadline:
                    raise RuntimeError("preceding Job did not complete before the bounded server-side wait expired")
                time.sleep(10)
            standalone = json.loads(subprocess.check_output(oc + ["get", "pods", "-n", "openshift-ingress",
                                               "-l", "router-resync-test", "-o", "json"]))
            if standalone["items"]:
                raise RuntimeError("a standalone test router remains; refusing overlapping comparisons")
        managed = json.loads(subprocess.check_output(oc + ["get", "pods", "-n", "openshift-ingress",
                                      "-l", "ingresscontroller.operator.openshift.io/deployment-ingresscontroller=default", "-o", "json"]))
        if any(p["spec"].get("nodeName") == plan["router_node"] for p in managed["items"]):
            raise RuntimeError("selected router worker has a managed router")
        save(root / "runner-environment.json", {"time": now(), "cluster_id": plan["cluster_id"],
             "identity": subprocess.check_output(oc + ["whoami"], text=True).strip(),
             "runner_node": state["runner_node"], "router_node": plan["router_node"],
             "api_server": "https://kubernetes.default.svc", "uses_local_client": False,
             "harness_sha256": hashlib.sha256(Path(__file__).with_name("router-resync-test.py").read_bytes()).hexdigest()})
        resume_from = os.environ.get("RESYNC_RESUME_FROM")
        for index, stage in enumerate(plan["stages"]):
            state.update(status="running", stage=stage["name"], updated=now())
            save(state_file, state)
            command = [sys.executable, "-u", str(Path(__file__).with_name("router-resync-test.py")), "run",
                       "--context", "admin", "--cluster-observer", "--results-dir", str(root / stage["name"]),
                       "--mode", stage["mode"], "--count", str(stage["count"]), "--node", plan["router_node"],
                       "--resync-seconds", str(stage["resync_seconds"]), *probe_flags(stage), *stage_options(stage)]
            for name in ("baseline", "candidate"):
                command += [f"--{name}-image", plan["images"][name]["reference"],
                            f"--{name}-source", plan["images"][name]["source"]]
            if resume_from and index == 0:
                # The harness verifies server, ownership, pod identity and the
                # completed unchanged-rule window before reusing evidence.
                command = resume_command(resume_from, root / stage["name"], stage, plan["images"])
            with (root / (stage["name"] + ".log")).open("w") as output:
                with subprocess.Popen(command, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True) as child:
                    for line in child.stdout:
                        output.write(line)
                        output.flush()
                        print(line, end="", flush=True)
                    if child.wait():
                        raise subprocess.CalledProcessError(child.returncode, command)
            summary = checks(root / stage["name"], plan["images"])
            state["completed_stages"].append({"name": stage["name"], "finished": now(), "summary": summary})
            save(state_file, state)
            # A smoke failure diagnoses the new collection path before scaling;
            # measured failures in the requested comparisons remain findings.
            if stage.get("smoke") and any(a["failed_probe_count"] or a["failed_certificate_probe_count"] or
                    a["certificate_probe_count"] < 2 for a in summary["arms"].values()):
                raise RuntimeError("server-run smoke checks failed; preserve artifacts before scaling")
        state.update(status="awaiting_report", finished=now())
        save(state_file, state)
    except Exception as error:
        state.update(status="failed", finished=now(), error=str(error))
        save(state_file, state)
        raise


if __name__ == "__main__":
    main()
