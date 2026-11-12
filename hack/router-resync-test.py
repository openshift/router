#!/usr/bin/env python3
"""Compare route informer resync costs using standalone OpenShift routers."""

import argparse
import base64
from bisect import bisect_left, bisect_right
from concurrent.futures import ThreadPoolExecutor, as_completed
import datetime
import hashlib
import json
import math
import os
from pathlib import Path
import re
import shutil
import signal
import socket
import ssl
import subprocess
import sys
import time
import urllib.request
import urllib.error
import urllib.parse


LABEL = "router-resync-test"
ROUTER_NAMESPACE = "openshift-ingress"
ROUTER_NAME = "resync-test"
METRIC_PREFIXES = ("process_", "go_", "template_router_", "rest_client_")


def utc():
    """Return an ISO timestamp suitable for joining samples and pod logs."""
    return datetime.datetime.now(datetime.timezone.utc).isoformat()


def write_json(path, value):
    """Persist a JSON artifact with readable, stable formatting."""
    path.write_text(json.dumps(value, indent=2) + "\n")


def append_json(path, value):
    """Append one independently readable observation."""
    with path.open("a") as stream:
        stream.write(json.dumps(value) + "\n")


def progress(directory, phase, **fields):
    """Persist the current stage so an interrupted run can be diagnosed."""
    write_json(directory / "progress.json", {"time": utc(), "phase": phase, **fields})


def epoch(timestamp):
    """Convert a Kubernetes RFC3339 timestamp to Unix seconds."""
    return datetime.datetime.fromisoformat(timestamp.replace("Z", "+00:00")).timestamp()


class OC:
    """Run oc with an explicit context and bounded requests."""

    def __init__(self, context):
        self.observer_endpoints = {}
        self.prefix = ["oc", "--context", context, "--request-timeout=30s"]
        self.stream_prefix = ["oc", "--context", context, "--request-timeout=0"]

    def run(self, *args, data=None, timeout=90):
        if os.environ.get("RESYNC_REQUIRE_DIRECT") and args[0] in ("exec", "port-forward"):
            raise RuntimeError("server-run tests prohibit exec and port-forward observations")
        result = subprocess.run(self.prefix + list(args), input=data, text=True,
                                capture_output=True, timeout=timeout, check=False)
        if result.returncode:
            raise RuntimeError(f"oc {' '.join(args[:5])}: {result.stderr.strip()}")
        return result.stdout

    def get(self, *args):
        return json.loads(self.run("get", *args, "-o", "json"))

    def apply(self, objects):
        self.run("apply", "--server-side", "--field-manager=router-resync-test", "-f", "-",
                 data=json.dumps({"apiVersion": "v1", "kind": "List", "items": objects}),
                 timeout=300)

    def spawn(self, args, output, errors):
        if os.environ.get("RESYNC_REQUIRE_DIRECT") and args[0] in ("exec", "port-forward"):
            raise RuntimeError("server-run tests prohibit exec and port-forward observations")
        return subprocess.Popen(self.stream_prefix + args, stdout=output, stderr=errors, text=True)

    def server(self):
        return self.run("config", "view", "--minify", "-o",
                        "jsonpath={.clusters[0].cluster.server}").strip()


def stop(process):
    """Reap a local oc process, including a blocked port forward or watch."""
    if process is None:
        return
    if process.poll() is None:
        process.terminate()
        try:
            process.wait(timeout=5)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=5)


def metadata(name, namespace, run_id, **labels):
    """Label every resource so collection and cleanup have the same scope."""
    result = {"name": name, "labels": {LABEL: run_id, **labels}}
    if namespace:
        result["namespace"] = namespace
    return result


def route(name, namespace, run_id, service, mode="plain", cert="", key=""):
    """Build one Route, keeping the probe independent of the scale workload."""
    spec = {"host": f"{name}.{namespace}.example.test", "to": {"kind": "Service", "name": service},
            "port": {"targetPort": "http"}}
    if mode == "inline":
        spec["tls"] = {"termination": "edge", "certificate": cert, "key": key}
    elif mode == "external":
        spec["tls"] = {"termination": "edge", "externalCertificate": {"name": name}}
    return {"apiVersion": "route.openshift.io/v1", "kind": "Route",
            "metadata": metadata(name, namespace, run_id, workload="bulk" if service == "bulk" else "probe"),
            "spec": spec}


def workload(namespace, config, cert="", key=""):
    """Yield resources without retaining thousands of certificate copies."""
    run_id = config["run_id"]
    yield {"apiVersion": "v1", "kind": "Namespace", "metadata": metadata(namespace, None, run_id)}
    for name in ("bulk", "probe"):
        yield {"apiVersion": "v1", "kind": "Service", "metadata": metadata(name, namespace, run_id),
               "spec": {"ports": [{"name": "http", "port": 8080, "targetPort": 8080}]}}
    yield {"apiVersion": "discovery.k8s.io/v1", "kind": "EndpointSlice",
           "metadata": metadata("probe", namespace, run_id,
                                **{"kubernetes.io/service-name": "probe", "endpointslice.kubernetes.io/managed-by": LABEL}),
           "addressType": "IPv4", "ports": [{"name": "http", "port": 8080, "protocol": "TCP"}],
           "endpoints": [{"addresses": ["192.0.2.10"], "conditions": {"ready": True}}]}
    if config["mode"] == "external":
        yield {"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role",
               "metadata": metadata("secret-reader", namespace, run_id),
               "rules": [{"apiGroups": [""], "resources": ["secrets"], "verbs": ["get", "list", "watch"]}]}
        yield {"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding",
               "metadata": metadata("secret-reader", namespace, run_id),
               "roleRef": {"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "secret-reader"},
               "subjects": [{"kind": "ServiceAccount", "name": "router", "namespace": ROUTER_NAMESPACE}]}
    yield route("probe", namespace, run_id, "probe")
    for index in range(config["count"]):
        name = f"r-{index:06d}"
        if config["mode"] == "external":
            yield {"apiVersion": "v1", "kind": "Secret", "type": "kubernetes.io/tls",
                   "metadata": metadata(name, namespace, run_id),
                   "data": {"tls.crt": base64.b64encode(cert.encode()).decode(),
                            "tls.key": base64.b64encode(key.encode()).decode()}}
        yield route(name, namespace, run_id, "bulk", config["mode"], cert, key)


def infrastructure(arm, config):
    """Build a router without changing the managed ingress deployment."""
    name, namespace = arm["deployment"], arm["namespace"]
    labels = {LABEL: config["run_id"], "app": name}
    args = ["--v=2", "--vmodule=reflector=4", f"--namespace={namespace}",
            f"--name={ROUTER_NAME}", "--router-canonical-hostname=resync.example.test",
            "--update-status=true", "--extended-validation=true", "--watch-endpoints=false",
            f"--allow-external-certificates={'true' if config['mode'] == 'external' else 'false'}",
            f"--resync-interval={config['resync_seconds']}s", "--metrics-type=haproxy",
            "--listen-addr=:1936"]
    container = {
        "name": "router", "image": arm["image"], "imagePullPolicy": "Always",
        "command": ["/usr/bin/openshift-router"], "args": args,
        "env": [{"name": "STATS_PORT", "value": "1936"},
                {"name": "STATS_USERNAME", "value": "resync"},
                {"name": "STATS_PASSWORD", "value": "resync-test"},
                # Limit per-backend exporter series so frequent Go/process
                # sampling does not primarily measure metrics serialization.
                {"name": "ROUTER_METRICS_HAPROXY_EXPORTED", "value": "4"},
                {"name": "ROUTER_SERVICE_HTTP_PORT", "value": "8080"},
                {"name": "ROUTER_SERVICE_HTTPS_PORT", "value": "8443"}],
        "resources": {"requests": {"cpu": config["cpu_request"], "memory": config["memory_request"]},
                      "limits": {"cpu": config["cpu_limit"], "memory": config["memory_limit"]}},
        "readinessProbe": {"httpGet": {"path": "/healthz/ready", "port": 1936},
                           "periodSeconds": 2, "failureThreshold": 300},
        "securityContext": {"allowPrivilegeEscalation": False, "readOnlyRootFilesystem": False,
                            "capabilities": {"drop": ["ALL"], "add": ["NET_BIND_SERVICE"]}},
    }
    if config.get("cluster_observer"):
        container["command"] = ["/usr/local/bin/resync-agent", "run", "/usr/bin/openshift-router"]
        container["env"].append({"name": "RESYNC_TEST_NAMESPACE", "value": namespace})
    deployment = {"apiVersion": "apps/v1", "kind": "Deployment",
                  "metadata": metadata(name, ROUTER_NAMESPACE, config["run_id"]),
                  "spec": {"replicas": 1,
                           # Let the collector's explicit startup timeout win
                           # over the Deployment's otherwise shorter default.
                           "progressDeadlineSeconds": max(60, config["startup_timeout"] + 30),
                           "selector": {"matchLabels": {"app": name}},
                           "template": {"metadata": {"labels": labels},
                                        "spec": {"serviceAccountName": "router", "terminationGracePeriodSeconds": 10,
                                                 "nodeSelector": {"kubernetes.io/arch": config["arch"]},
                                                 "containers": [container]}}}}
    if config.get("node"):
        deployment["spec"]["template"]["spec"]["nodeSelector"]["kubernetes.io/hostname"] = config["node"]
    # The managed ingress namespace may have deny-all ingress and egress policies.
    policy = {"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy",
              "metadata": metadata(name, ROUTER_NAMESPACE, config["run_id"]),
              "spec": {"podSelector": {"matchLabels": {"app": name}},
                       "policyTypes": ["Ingress", "Egress"], "ingress": [{}], "egress": [{}]}}
    return [policy, deployment]


def create_certificate(root, namespaces, stem):
    """Generate a certificate valid for both arms without exposing its key."""
    if os.environ.get("RESYNC_CERT_GENERATOR"):
        subprocess.run([os.environ["RESYNC_CERT_GENERATOR"], "certificate", "--out-stem", str(root / stem),
                        "--namespaces", ",".join(namespaces)], check=True)
        return (root / f"{stem}.crt").read_text(), (root / f"{stem}.key").read_text()
    subject_names = ",".join(f"DNS:*.{namespace}.example.test" for namespace in namespaces)
    subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-sha256", "-nodes",
                    "-days", "7", "-subj", "/CN=resync.example.test", "-addext",
                    "subjectAltName=" + subject_names, "-keyout", str(root / f"{stem}.key"),
                    "-out", str(root / f"{stem}.crt")], check=True,
                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    return (root / f"{stem}.crt").read_text(), (root / f"{stem}.key").read_text()


def render(args):
    """Create inspectable manifests without contacting a cluster."""
    root = Path(args.results_dir).resolve()
    root.mkdir(parents=True, exist_ok=True)
    if any(root.iterdir()):
        raise RuntimeError(f"results directory must be empty: {root}")
    config = vars(args).copy()
    config.pop("function", None)
    config["run_id"] = datetime.datetime.now(datetime.timezone.utc).strftime("rr-%m%d%H%M%S") + f"-{os.getpid()}"
    config["results_dir"] = str(root)
    config["harness_sha256"] = hashlib.sha256(Path(__file__).read_bytes()).hexdigest()
    config["arms"] = [{"name": name, "image": config[f"{name}_image"],
                       "namespace": f"{config['run_id']}-{name}",
                       "deployment": f"{config['run_id']}-{name}"}
                      for name in args.order.split(",")]
    cert = key = ""
    if args.mode != "plain":
        namespaces = [arm["namespace"] for arm in config["arms"]]
        cert, key = create_certificate(root, namespaces, "tls")
        if args.mode == "external":
            create_certificate(root, namespaces, "tls-rotation")
    for arm in config["arms"]:
        directory = root / arm["name"]
        directory.mkdir()
        write_json(directory / "router.json", {"apiVersion": "v1", "kind": "List", "items": infrastructure(arm, config)})
        batch = []
        number = 0
        for obj in workload(arm["namespace"], config, cert, key):
            batch.append(obj)
            if len(batch) == 100:
                write_json(directory / f"workload-{number:04d}.json", {"apiVersion": "v1", "kind": "List", "items": batch})
                batch = []
                number += 1
        if batch:
            write_json(directory / f"workload-{number:04d}.json", {"apiVersion": "v1", "kind": "List", "items": batch})
    write_json(root / "run.json", config)
    return config


def admitted(route_object, host=None):
    """Check only the standalone router's ingress, ignoring default ingress."""
    return any(ingress.get("routerName") == ROUTER_NAME and
               (host is None or ingress.get("host") == host) and
               any(c.get("type") == "Admitted" and c.get("status") == "True"
                   for c in ingress.get("conditions", []))
               for ingress in route_object.get("status", {}).get("ingress", []))


def parse_metrics(body):
    """Keep relevant samples, preserving labels and absent metrics."""
    result = {}
    for line in body.splitlines():
        if line.startswith(METRIC_PREFIXES):
            match = re.match(r"(\w+(?:\{.*\})?)\s+(\S+)", line)
            if match:
                value = float(match[2])
                if math.isfinite(value):
                    result[match[1]] = value
    return result


def field(line, name):
    """Read both klog and klogr key/value spellings."""
    match = re.search(r'(?:^|\s)"?' + re.escape(name) + r'"?=(?:"([^"]*)"|(\S+))', line)
    return (match[1] if match[1] is not None else match[2]) if match else None


def resyncs(log_text):
    """Identify resyncs conservatively when client-go reuses reflector names."""
    reflectors = {}
    lines = list(dict.fromkeys(log_text.splitlines()))
    for line in lines:
        if "Starting reflector" not in line:
            continue
        name, kind, period = field(line, "reflector"), field(line, "type"), field(line, "resyncPeriod")
        if name and kind and period != "0s":
            reflectors.setdefault(name, {})[kind] = period
    route_names = {name for name, kinds in reflectors.items()
                   if any(kind in ("*v1.Route", "v1.Route", "Route") for kind in kinds)}
    markers = {name: [] for name in route_names}
    for line in lines:
        name = field(line, "reflector")
        if "Forcing resync" in line and name in route_names:
            try:
                timestamp = line.split()[0]
                markers[name].append({"time": timestamp, "epoch": epoch(timestamp)})
            except (ValueError, IndexError):
                continue
    events = []
    for name, entries in markers.items():
        kinds = reflectors[name]
        if len(kinds) == 1:
            events.extend(entries)
            continue
        # Recent client-go versions give several reflectors the same call-site
        # name. Requiring one marker per active reflector in a short burst
        # establishes a complete cycle without counting each marker as a Route
        # resync. Skip incomplete groups, including initial ticks before every
        # informer's handler has become eligible for its first resync.
        periods = set(kinds.values())
        if None in periods or len(periods) != 1:
            raise RuntimeError("cannot distinguish shared reflector names with different or unknown resync periods")
        duration = sum(float(number) * {"h": 3600, "m": 60, "s": 1}[unit]
                       for number, unit in re.findall(r"(\d+(?:\.\d+)?)(h|m|s)", next(iter(periods))))
        window = min(30, duration / 4)
        if window <= 0:
            raise RuntimeError("cannot identify a positive shared reflector resync period")
        groups = []
        for entry in entries:
            if not groups or entry["epoch"] - groups[-1][0]["epoch"] > window:
                groups.append([])
            groups[-1].append(entry)
        for group in groups:
            if len(group) == len(kinds):
                events.append({**group[-1], "first_marker_epoch": group[0]["epoch"],
                               "last_marker_epoch": group[-1]["epoch"],
                               "marker_count": len(group), "reflector_types": sorted(kinds),
                               "evidence": "complete shared-name reflector group"})
    return sorted(events, key=lambda event: event["epoch"])


def resync_has_samples(event, timestamps, sample_seconds):
    """Require nearby metrics before and after the entire reflector group."""
    first = event.get("first_marker_epoch", event["epoch"])
    last = event.get("last_marker_epoch", event["epoch"])
    before, after = bisect_left(timestamps, first) - 1, bisect_right(timestamps, last)
    near = max(10, sample_seconds * 3)
    return before >= 0 and after < len(timestamps) and first - timestamps[before] <= near and timestamps[after] - last <= near


class ObservationTimeout(RuntimeError):
    """Distinguish an unobserved result from an API or process failure."""


def wait_until(predicate, timeout, description, interval=1):
    """Wait for an observable result; propagate API and process failures."""
    deadline = time.monotonic() + timeout
    while True:
        if predicate():
            return
        if time.monotonic() >= deadline:
            raise ObservationTimeout(f"timed out waiting for {description}")
        time.sleep(interval)


def pod(oc, arm):
    """Require exactly one live pod to keep the measurement unambiguous."""
    pods = [p for p in oc.get("pods", "-n", ROUTER_NAMESPACE, "-l", f"app={arm['deployment']}")["items"]
            if not p["metadata"].get("deletionTimestamp")]
    if len(pods) != 1:
        raise RuntimeError(f"expected one test router pod, found {len(pods)}")
    return pods[0]


def preflight(oc, config, root, existing_namespaces=()):
    """Capture cluster provenance and validate prerequisites before mutations."""
    version = oc.get("clusterversion", "version")
    write_json(root / "clusterversion.json", version)
    actual = version.get("status", {}).get("desired", {}).get("version", "")
    if actual != "4.22.17":
        raise RuntimeError(f"expected stock OCP 4.22.17, found {actual!r}")
    if oc.run("auth", "can-i", "*", "*", "--all-namespaces").strip() != "yes":
        raise RuntimeError("cluster-admin privileges are required")
    oc.get("serviceaccount", "router", "-n", ROUTER_NAMESPACE)
    write_json(root / "managed-router-before.json", oc.get("deployment", "router-default", "-n", ROUTER_NAMESPACE))
    write_json(root / "featuregates.json", oc.get("featuregate", "cluster"))
    nodes = oc.get("nodes")
    write_json(root / "nodes.json", nodes)
    eligible = [node for node in nodes["items"]
                if node["metadata"]["labels"].get("kubernetes.io/arch") == config["arch"]
                and not node.get("spec", {}).get("unschedulable")
                and any(c["type"] == "Ready" and c["status"] == "True" for c in node.get("status", {}).get("conditions", []))]
    if config.get("node"):
        eligible = [n for n in eligible if n["metadata"]["labels"].get("kubernetes.io/hostname") == config["node"]]
    eligible = [n for n in eligible if not any(t.get("effect") in ("NoSchedule", "NoExecute")
                                             for t in n.get("spec", {}).get("taints", []))]
    if not eligible:
        raise RuntimeError("no ready, schedulable node matches the requested architecture/node")
    eligible.sort(key=lambda n: ("node-role.kubernetes.io/worker" not in n["metadata"]["labels"], n["metadata"]["name"]))
    config["node"] = eligible[0]["metadata"]["labels"]["kubernetes.io/hostname"]
    # Do not change FeatureGates on a factory cluster. The server dry run below
    # checks externalCertificate availability when that workload is requested.
    for arm in config["arms"]:
        existing = json.loads(oc.run("get", "namespace", arm["namespace"], "--ignore-not-found", "-o", "json").strip() or "null")
        if existing and arm["namespace"] in existing_namespaces:
            check_owned(existing, config)
        elif existing:
            raise RuntimeError(f"namespace already exists: {arm['namespace']}")
    config["server"] = oc.server()
    write_json(root / "run.json", config)
    for arm in config["arms"]:
        write_json(root / arm["name"] / "router.json", {"apiVersion": "v1", "kind": "List", "items": infrastructure(arm, config)})


def check_owned(obj, config):
    """Refuse cleanup of resources not owned by this recorded run."""
    if obj["metadata"].get("labels", {}).get(LABEL) != config["run_id"]:
        raise RuntimeError(f"resource is not owned by this run: {obj['metadata']['name']}")


def cleanup_arm(oc, arm, config):
    """Delete only explicitly named, ownership-checked test resources."""
    for kind, name, namespace in (("deployment", arm["deployment"], ROUTER_NAMESPACE),
                                  ("networkpolicy", arm["deployment"], ROUTER_NAMESPACE),
                                  ("namespace", arm["namespace"], None)):
        scope = ["-n", namespace] if namespace else []
        raw = oc.run("get", kind, name, *scope, "--ignore-not-found", "-o", "json")
        if raw.strip():
            check_owned(json.loads(raw), config)
            oc.run("delete", kind, name, *scope, "--request-timeout=0", "--wait=true", "--timeout=180s", timeout=210)
    wait_until(lambda: not oc.get("pods", "-n", ROUTER_NAMESPACE, "-l", f"app={arm['deployment']}")["items"],
               180, "test router pod termination")


def snapshot_routes(oc, arm, destination):
    """Save the unchanged workload separately from the intentionally changing probe."""
    write_json(destination, oc.get("routes", "-n", arm["namespace"], "-l", "workload=bulk"))


def snapshot_cgroup(oc, pod_name, destination):
    """Record container CPU usage/throttling when cgroup v2 exposes it."""
    try:
        if observer_target(oc, pod_name):
            write_json(destination, {"time": utc(), **observer_get(oc, pod_name, "/cgroup")})
            return
        body = oc.run("exec", "-n", ROUTER_NAMESPACE, pod_name, "-c", "router", "--",
                      "cat", "/sys/fs/cgroup/cpu.stat")
        values = {name: int(value) for name, value in (line.split() for line in body.splitlines())}
        write_json(destination, {"time": utc(), "cpu_stat": values})
    except (RuntimeError, ValueError, OSError, subprocess.SubprocessError) as error:
        write_json(destination, {"time": utc(), "cpu_stat": None, "error": str(error)})


def check_external_field(oc, arm, config):
    """Reject API servers that silently prune the feature-gated field."""
    test_route = route("feature-check", arm["namespace"], config["run_id"], "bulk", "external")
    test_route["spec"]["tls"]["externalCertificate"]["name"] = "r-000000"
    returned = json.loads(oc.run("create", "--dry-run=server", "-o", "json", "-f", "-", data=json.dumps(test_route)))
    if returned.get("spec", {}).get("tls", {}).get("externalCertificate", {}).get("name") != "r-000000":
        raise RuntimeError("API server did not preserve spec.tls.externalCertificate; the feature must already be enabled")


class ProbeTransportUnavailable(RuntimeError):
    """Mark a probe as unobservable after bounded transient transport retries."""


class ObserverTransportError(RuntimeError):
    """Identify direct observation transport loss without guessing its cause."""


def observer_target(oc, pod_name):
    """Return an explicitly registered direct endpoint, including with mocked clients."""
    endpoints = getattr(oc, "observer_endpoints", None)
    return endpoints.get(pod_name) if isinstance(endpoints, dict) else None


def observer_get(oc, pod_name, path, **query):
    """Read boolean file observations directly over the cluster pod network."""
    target = observer_target(oc, pod_name)
    url = target["observer_url"] + path
    if query:
        url += "?" + urllib.parse.urlencode(query)
    try:
        with urllib.request.urlopen(url, timeout=5) as response:
            return json.loads(response.read())
    except urllib.error.HTTPError as error:
        raise RuntimeError(f"observer HTTP {error.code}") from error
    except (urllib.error.URLError, TimeoutError, ConnectionError) as error:
        raise ObserverTransportError(f"direct observer unavailable: {error}") from error


def register_observer(oc, pod_name, router_pod):
    """Require in-cluster execution before enabling direct pod observations."""
    if not os.environ.get("KUBERNETES_SERVICE_HOST") or not Path(
            "/var/run/secrets/kubernetes.io/serviceaccount/token").is_file():
        raise RuntimeError("--cluster-observer must execute inside its Kubernetes Job")
    address = router_pod["status"].get("podIP")
    if not address:
        raise RuntimeError("router pod has no IP")
    oc.observer_endpoints[pod_name] = {"pod_ip": address, "observer_url": f"http://{address}:8181"}


def probe_request(function, operation, events):
    """Retry only transient errors for the probe's reads and idempotent patches."""
    transient = ("context deadline exceeded", "connection reset by peer", "connection refused",
                 "i/o timeout", "tls handshake timeout", "unexpected eof", "client connection lost",
                 "server is currently unable to handle the request")
    for attempt in range(3):
        try:
            return function()
        except (RuntimeError, subprocess.TimeoutExpired) as error:
            if not isinstance(error, (subprocess.TimeoutExpired, ObserverTransportError)) and not any(reason in str(error).lower() for reason in transient):
                raise
            events.append({"time": utc(), "operation": operation, "attempt": attempt + 1,
                           "will_retry": attempt < 2, "error": str(error)})
            if attempt == 2:
                raise ProbeTransportUnavailable(f"{operation}: transient transport failed after three attempts") from error
            time.sleep(1)


def probe(oc, arm, pod_name, sequence, timeout):
    """Measure propagation while separating transport loss from router timeouts."""
    namespace = arm["namespace"]
    host = f"probe-{sequence}.{namespace}.example.test"
    stages = ("status_seconds", "route_config_seconds", "endpoint_config_seconds")
    result = {"started_epoch": time.time(), "sequence": sequence, "transport_errors": [],
              "timed_out_stages": [], **dict.fromkeys(stages)}
    status = None

    def read(*args):
        return probe_request(lambda: oc.get(*args), "get " + args[0], result["transport_errors"])

    def run(*args):
        return probe_request(lambda: oc.run(*args), " ".join(args[:2]), result["transport_errors"])

    def observed(predicate, description, stage_start, stage):
        try:
            wait_until(predicate, timeout, description, 0.5)
            return time.time() - stage_start
        except ObservationTimeout:
            result["timed_out_stages"].append(stage)
            return None

    def configured(value, filename):
        if observer_target(oc, pod_name):
            kind = "host" if filename.endswith("os_http_be.map") else "endpoint"
            return probe_request(lambda: observer_get(oc, pod_name, "/check", kind=kind, value=value)["present"],
                                 "router file observation", result["transport_errors"])
        # Arguments are passed directly to grep; hosts/IPs are never shell code.
        try:
            run("exec", "-n", ROUTER_NAMESPACE, pod_name, "-c", "router", "--",
                "grep", "-F", "-q", "--", value, filename)
            return True
        except RuntimeError as error:
            if "exit code 1" in str(error):
                return False
            raise

    try:
        endpoints = read("endpointslice", "probe", "-n", namespace).get("endpoints", [])
        addresses = {address for endpoint in endpoints for address in endpoint.get("addresses", [])}
        address = "192.0.2.10" if "192.0.2.11" in addresses else "192.0.2.11"
        started = time.time()
        result["started_epoch"] = started
        result["route_patch_sent_epoch"] = started
        run("patch", "route", "probe", "-n", namespace, "--type=merge", "-p", json.dumps({"spec": {"host": host}}))
        result["route_patch_ack_epoch"] = time.time()
        # Status can be suppressed while configuration still converges. The
        # separate status worker preserves both observations independently.
        with ThreadPoolExecutor(max_workers=1) as executor:
            status = executor.submit(observed, lambda: admitted(read("route", "probe", "-n", namespace), host),
                                     "probe route status", started, "status_seconds")
            # HAProxy host maps contain regexp-escaped DNS names.
            result["route_config_seconds"] = observed(
                lambda: configured(host.replace(".", "\\."), "/var/lib/haproxy/conf/os_http_be.map"),
                "probe host map", started, "route_config_seconds")
            endpoint_start = time.time()
            run("patch", "endpointslice", "probe", "-n", namespace, "--type=merge", "-p",
                json.dumps({"endpoints": [{"addresses": [address], "conditions": {"ready": True}}]}))
            result["endpoint_config_seconds"] = observed(
                lambda: configured(address + ":8080", "/var/lib/haproxy/conf/haproxy.config"),
                "probe endpoint configuration", endpoint_start, "endpoint_config_seconds")
    except ProbeTransportUnavailable as error:
        result["transport_error"] = str(error)
    finally:
        if status is not None:
            try:
                result["status_seconds"] = status.result()
            except ProbeTransportUnavailable as error:
                result["transport_error"] = str(error)
    result["failed_stages"] = [name for name in stages if result[name] is None]
    if result["timed_out_stages"]:
        result["timeout_seconds"] = timeout
    if result["failed_stages"] and not result.get("transport_error"):
        try:
            result["route_at_timeout"] = read("route", "probe", "-n", namespace)
        except ProbeTransportUnavailable as error:
            result["snapshot_error"] = str(error)
    result["time"] = utc()
    return result


def served_certificate(oc, arm, pod_name, cert, timeout, directory):
    """Check the public certificate actually served for the external route's SNI."""
    target = observer_target(oc, pod_name)
    if target:
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
        context.check_hostname = False
        context.verify_mode = ssl.CERT_NONE
        expected = ssl.PEM_cert_to_DER_cert(cert)
        def direct_matches():
            try:
                with socket.create_connection((target["pod_ip"], 8443), timeout=2) as connection:
                    with context.wrap_socket(connection, server_hostname=f"r-000000.{arm['namespace']}.example.test") as tls:
                        return tls.getpeercert(binary_form=True) == expected
            except (OSError, ssl.SSLError):
                return False
        wait_until(direct_matches, timeout, "rotated certificate served directly by HAProxy", 0.25)
        return
    stamp = time.time_ns()
    path = directory / f"tls-forward-{stamp}.log"
    process = None
    with path.open("w") as output, path.with_suffix(".stderr").open("w") as errors:
        try:
            process = oc.spawn(["port-forward", "--address=127.0.0.1", "-n", ROUTER_NAMESPACE,
                                "pod/" + pod_name, ":8443"], output, errors)
            def listening():
                if process.poll() is not None:
                    raise ProbeTransportUnavailable("TLS port-forward exited before listening")
                return re.search(r"Forwarding from 127\.0\.0\.1:(\d+)", path.read_text())
            try:
                wait_until(listening, min(timeout, 30), "TLS port forward", 0.1)
            except ObservationTimeout as error:
                raise ProbeTransportUnavailable("TLS port-forward never became ready") from error
            match = listening()
            context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
            # These are generated self-signed fixtures. Compare the exact
            # public DER certificate instead of using a public trust store.
            context.check_hostname = False
            context.verify_mode = ssl.CERT_NONE
            expected = ssl.PEM_cert_to_DER_cert(cert)
            def matches():
                try:
                    with socket.create_connection(("127.0.0.1", int(match[1])), timeout=2) as connection:
                        with context.wrap_socket(connection, server_hostname=f"r-000000.{arm['namespace']}.example.test") as tls:
                            return tls.getpeercert(binary_form=True) == expected
                except (OSError, ssl.SSLError):
                    return False
            wait_until(matches, timeout, "rotated certificate served by HAProxy", 0.25)
        finally:
            stop(process)


def certificate_probe(oc, arm, pod_name, cert, key, timeout, directory):
    """Rotate one external Secret and observe its public certificate on disk."""
    result = {"transport_errors": [], "certificate_config_seconds": None,
              "certificate_served_seconds": None, "failed_stages": []}
    started = time.time()
    result["patch_sent_epoch"] = started
    # Match a public signature line, never the private key, in the router's
    # generated PEM. Distinct generated certificates have distinct signatures.
    token = cert.strip().splitlines()[-2]
    filename = f"/var/lib/haproxy/router/certs/{arm['namespace']}:r-000000.pem"
    def request(*args):
        return probe_request(lambda: oc.run(*args), " ".join(args[:2]), result["transport_errors"])
    def configured():
        if observer_target(oc, pod_name):
            return probe_request(lambda: observer_get(oc, pod_name, "/check", kind="certificate", value=token)["present"],
                                 "public certificate observation", result["transport_errors"])
        try:
            request("exec", "-n", ROUTER_NAMESPACE, pod_name, "-c", "router", "--",
                    "grep", "-F", "-q", "--", token, filename)
            return True
        except RuntimeError as error:
            if "exit code 1" in str(error):
                return False
            raise
    try:
        request("patch", "secret", "r-000000", "-n", arm["namespace"], "--type=merge", "-p",
                json.dumps({"data": {"tls.crt": base64.b64encode(cert.encode()).decode(),
                                     "tls.key": base64.b64encode(key.encode()).decode()}}))
        result["patch_ack_epoch"] = time.time()
        try:
            wait_until(configured, timeout, "rotated external certificate in router PEM", 0.25)
            result["certificate_config_seconds"] = time.time() - started
        except ObservationTimeout:
            result.update(failed_stages=["certificate_config_seconds"], timeout_seconds=timeout)
        served_certificate(oc, arm, pod_name, cert, timeout, directory)
        result["certificate_served_seconds"] = time.time() - started
    except ObservationTimeout:
        result.update(timeout_seconds=timeout)
    except ProbeTransportUnavailable as error:
        result.update(transport_error=str(error))
    result["failed_stages"] = [stage for stage in ("certificate_config_seconds", "certificate_served_seconds")
                               if result[stage] is None]
    result["time"] = utc()
    return result


def scheduled_probe(oc, arm, pod_name, sequence, timeout, target, root, external):
    """Send route and certificate changes near a predicted refresh start."""
    time.sleep(max(0, target - time.time()))
    with ThreadPoolExecutor(max_workers=2) as executor:
        route_result = executor.submit(probe, oc, arm, pod_name, sequence, timeout)
        certificate_result = None
        if external:
            stem = "tls-rotation" if sequence % 2 else "tls"
            cert, key = (root / f"{stem}.crt").read_text(), (root / f"{stem}.key").read_text()
            certificate_result = executor.submit(certificate_probe, oc, arm, pod_name, cert, key, timeout, root / arm["name"])
        result = route_result.result()
        result["scheduled_epoch"] = target
        if certificate_result is not None:
            result["certificate_change"] = certificate_result.result()
    return result


def next_refresh_target(events, seconds, scheduled, now):
    """Select each future predicted group once, skipping already missed targets."""
    if not events:
        return None
    target = events[-1].get("first_marker_epoch", events[-1]["epoch"]) + seconds
    return target if target > now and target not in scheduled else None


def reconnect_streams(oc, processes, commands, streams, directory, port, restarts):
    """Reconnect ended observer streams and explicitly record possible gaps."""
    names = ("router log", "Route watch", "metrics port forward")
    for index, process in enumerate(processes):
        code = process.poll()
        if code is None:
            continue
        while True:
            now = time.time()
            recent = [stamp for stamp in restarts[index] if now - stamp < 60]
            if len(recent) >= 3:
                raise RuntimeError(f"{names[index]} repeatedly stopped; inspect its stderr and stream-restarts.jsonl")
            restarts[index] = recent + [now]
            command = list(commands[index])
            gap = {"time": utc(), "epoch": now, "stream": names[index], "exit_code": code,
                   "event_gap_possible": index == 1}
            if index == 0:
                for line in reversed((directory / "router.log").read_text().splitlines()):
                    try:
                        timestamp = line.split()[0]
                        epoch(timestamp)
                    except (ValueError, IndexError):
                        continue
                    command.append("--since-time=" + timestamp)
                    gap["since_time"] = timestamp
                    break
            if index == 2:
                command[-1] = str(port) + ":1936"
                offset = (directory / "port-forward.log").stat().st_size
            processes[index] = oc.spawn(command, streams[index * 2], streams[index * 2 + 1])
            append_json(directory / "stream-restarts.jsonl", gap)
            if index != 2:
                break
            def listening():
                with (directory / "port-forward.log").open() as output:
                    output.seek(offset)
                    return f"Forwarding from 127.0.0.1:{port}" in output.read()
            failure = "process exited before listening"
            try:
                wait_until(lambda: listening() or processes[index].poll() is not None,
                           30, "reconnected metrics port forward", 0.2)
            except ObservationTimeout:
                failure = "startup deadline exceeded"
            if listening():
                break
            append_json(directory / "stream-startup-failures.jsonl", {"time": utc(), "stream": names[index],
                        "reason": failure, "exit_code": processes[index].poll()})
            stop(processes[index])
            code = processes[index].poll()
            time.sleep(1)


def measure(oc, arm, config, directory):
    """Observe a quiet resync followed by a resync with periodic change probes."""
    processes = []
    streams = []
    commands = []
    probe_executor = ThreadPoolExecutor(max_workers=1)
    pending_probe = None
    try:
        started = time.time()
        expected_uid = config.get("resume_existing_pods", {}).get(arm["name"])
        reused_quiet = config.get("reused_quiet_windows", {}).get(arm["name"])
        if reused_quiet and reused_quiet["pod_uid"] != expected_uid:
            raise RuntimeError("cannot reuse quiet window without its original router pod")
        if not expected_uid:
            objects = json.loads((directory / "router.json").read_text())["items"]
            progress(directory, "starting_router")
            oc.apply(objects)
            oc.run("rollout", "status", "deployment/" + arm["deployment"], "-n", ROUTER_NAMESPACE,
                   "--request-timeout=0", f"--timeout={config['startup_timeout']}s", timeout=config["startup_timeout"] + 30)
        router_pod = pod(oc, arm)
        if expected_uid and router_pod["metadata"]["uid"] != expected_uid:
            raise RuntimeError("cannot resume: the original router pod UID changed")
        write_json(directory / ("pod-resume.json" if expected_uid else "pod-start.json"), router_pod)
        status = router_pod["status"]["containerStatuses"][0]
        if status.get("restartCount", 0):
            raise RuntimeError("router restarted during startup; inspect artifacts")
        if arm["name"] in config.get("resume_startup_pods", []):
            def same_pod_ready():
                current = pod(oc, arm)
                if current["metadata"]["uid"] != expected_uid or any(
                        c.get("restartCount", 0) for c in current.get("status", {}).get("containerStatuses", [])):
                    raise RuntimeError("router pod was replaced or restarted while resuming startup")
                return any(c.get("type") == "Ready" and c.get("status") == "True"
                           for c in current.get("status", {}).get("conditions", []))
            wait_until(same_pod_ready, config["startup_timeout"], "original router pod Ready", 2)
            router_pod = pod(oc, arm)
            write_json(directory / "pod-resume.json", router_pod)
        if not expected_uid:
            ready = next(c for c in router_pod["status"]["conditions"] if c["type"] == "Ready")
            write_json(directory / "startup.json", {"wall_seconds": time.time() - started,
                       "container_to_ready_seconds": epoch(ready["lastTransitionTime"]) - epoch(status["state"]["running"]["startedAt"]),
                       "image_id": status.get("imageID"), "node": router_pod["spec"]["nodeName"]})
        pod_name = router_pod["metadata"]["name"]
        if config.get("cluster_observer"):
            register_observer(oc, pod_name, router_pod)
            write_json(directory / "execution.json", {"location": "Kubernetes Job", "hostname": socket.gethostname(),
                       "direct_endpoints": observer_target(oc, pod_name), "observer": observer_get(oc, pod_name, "/status"),
                       "api_server": oc.server(), "uses_exec": False, "uses_port_forward": False})
        for filename, command in (("router.log", ["logs", "-n", ROUTER_NAMESPACE, pod_name, "-c", "router", "--timestamps=true", "--follow"]),
                                  ("route-watch.json", ["get", "routes", "-n", arm["namespace"], "-l", "workload=bulk", "--watch-only", "--output-watch-events", "-o", "json"])):
            output, errors = (directory / filename).open("w"), (directory / (filename + ".stderr")).open("w")
            streams.extend([output, errors])
            commands.append(command)
            processes.append(oc.spawn(command, output, errors))
        def all_admitted():
            routes = oc.get("routes", "-n", arm["namespace"], "-l", "workload=bulk")["items"]
            accepted = sum(admitted(route) for route in routes)
            progress(directory, "waiting_for_admission", routes=len(routes), admitted=accepted, expected=config["count"])
            return len(routes) == config["count"] and accepted == config["count"]

        wait_until(all_admitted, config["startup_timeout"], "all test routes admitted", 5)
        time.sleep(config["settle_seconds"])
        port = None
        if config.get("cluster_observer"):
            metrics_url = f"http://{router_pod['status']['podIP']}:1936/metrics"
        else:
            forward_log = directory / "port-forward.log"
            output, errors = forward_log.open("w"), (directory / "port-forward.stderr").open("w")
            streams.extend([output, errors])
            commands.append(["port-forward", "--address=127.0.0.1", "-n", ROUTER_NAMESPACE,
                             "pod/" + pod_name, ":1936"])
            processes.append(oc.spawn(commands[-1], output, errors))
            wait_until(lambda: "Forwarding from 127.0.0.1:" in forward_log.read_text(), 30, "metrics port forward")
            port = re.search(r"Forwarding from 127\.0\.0\.1:(\d+)", forward_log.read_text())[1]
            metrics_url = f"http://127.0.0.1:{port}/metrics"
        request = urllib.request.Request(metrics_url, headers={
            "Authorization": "Basic " + base64.b64encode(b"resync:resync-test").decode()})
        snapshot_routes(oc, arm, directory / ("routes-resume.json" if reused_quiet else "routes-before.json"))
        snapshot_cgroup(oc, pod_name, directory / ("cgroup-resume.json" if reused_quiet else "cgroup-before.json"))
        observation_start = time.time()
        progress(directory, "observing", started_epoch=observation_start)
        observation = {"started_epoch": observation_start, "time": utc()}
        if reused_quiet:
            observation.update(started_epoch=reused_quiet["started_epoch"], resumed_epoch=observation_start,
                               reused_quiet_from=reused_quiet["source_results"])
            append_json(directory / "metric-gaps.jsonl", {"time": utc(), "reason": "reused completed quiet window; collection interrupted",
                        "started_epoch": reused_quiet["quiet_end_epoch"], "finished_epoch": observation_start})
        write_json(directory / "observation.json", observation)
        deadline = observation_start + config["resync_seconds"] * (config["cycles"] + 1) + config["tail_seconds"] + 300
        last_probe, sequence, last_heartbeat = 0, 0, 0
        if expected_uid:
            host = oc.get("route", "probe", "-n", arm["namespace"]).get("spec", {}).get("host", "")
            previous_sequence = re.match(r"probe-(\d+)\.", host)
            sequence = int(previous_sequence[1]) if previous_sequence else 0
        quiet_end = reused_quiet["quiet_end_epoch"] if reused_quiet else None
        carried_events = reused_quiet["route_resyncs"] if reused_quiet else []
        events = []
        restarts = [[], [], []]
        metric_failures = 0
        sample_times = []
        excluded_groups = set()
        extended_deadline = False
        scheduled_targets = set()
        while True:
            tick = time.monotonic()
            if time.time() > deadline:
                raise RuntimeError(f"only {len(events)} Route resyncs observed before timeout; no timing-based pass is inferred")
            reconnect_streams(oc, processes, commands, streams, directory, port, restarts)
            try:
                with urllib.request.urlopen(request, timeout=5) as response:
                    metrics = parse_metrics(response.read().decode())
            except (urllib.error.URLError, TimeoutError, ConnectionError) as error:
                metric_failures += 1
                append_json(directory / "metric-gaps.jsonl", {"time": utc(), "error": str(error),
                            "consecutive_failures": metric_failures})
                if config.get("cluster_observer"):
                    time.sleep(1)
                    continue
                timed_out = isinstance(error, TimeoutError) or isinstance(getattr(error, "reason", None), TimeoutError)
                # A stalled HTTP request does not prove that the forwarding
                # process is dead. Avoid cycling healthy forwards every five
                # seconds during a brief connection stall.
                if timed_out and processes[2].poll() is None and metric_failures % 3:
                    continue
                stop(processes[2])
                reconnect_streams(oc, processes, commands, streams, directory, port, restarts)
                continue
            metric_failures = 0
            if "process_cpu_seconds_total" not in metrics or "template_router_reload_seconds_count" not in metrics:
                raise RuntimeError("required process/reload metrics are missing")
            candidates = [e for e in resyncs((directory / "router.log").read_text()) if e["epoch"] >= observation_start]
            now = time.time()
            # Keep the first observed cycle quiet, including its tail. Later
            # cycles include probes, whose reloads are expected and separated.
            phase = "probes" if quiet_end is not None and config["probe_interval"] else "quiet"
            append_json(directory / "samples.jsonl", {"time": utc(), "epoch": now, "phase": phase, "metrics": metrics})
            sample_times.append(now)
            events = carried_events + [e for e in candidates if resync_has_samples(e, sample_times, config["sample_seconds"])]
            for event in candidates:
                if now > event["epoch"] + max(10, config["sample_seconds"] * 3) and event not in events and event["epoch"] not in excluded_groups:
                    excluded_groups.add(event["epoch"])
                    append_json(directory / "resync-observation-gaps.jsonl", {"time": utc(), "event": event,
                                "reason": "metrics did not bracket the complete reflector group"})
                    # Allow one extra interval to replace an unobserved cycle,
                    # while keeping sustained collection failures bounded.
                    if not extended_deadline:
                        deadline += config["resync_seconds"]
                        extended_deadline = True
            if events and quiet_end is None and now >= events[0]["epoch"] + config["tail_seconds"]:
                quiet_end = now
                snapshot_routes(oc, arm, directory / "routes-quiet-end.json")
                snapshot_cgroup(oc, pod_name, directory / "cgroup-quiet-end.json")
            if pending_probe is not None and pending_probe.done():
                append_json(directory / "probes.jsonl", pending_probe.result())
                pending_probe = None
                last_probe = now
            all_groups_observed = len(events) >= config["cycles"]
            # Anchor the tail to the required final group. A fast probe may
            # finish before that tail ends; scheduling another future probe
            # would otherwise keep moving completion to the next resync.
            covered = all_groups_observed and now >= events[config["cycles"] - 1]["epoch"] + config["tail_seconds"]
            if phase == "probes" and pending_probe is None and not all_groups_observed and now - last_probe >= config["probe_interval"]:
                if config.get("probe_at_resync"):
                    target = next_refresh_target(events, config["resync_seconds"], scheduled_targets, now)
                    if target is not None:
                        scheduled_targets.add(target)
                        sequence += 1
                        pending_probe = probe_executor.submit(scheduled_probe, oc, arm, pod_name, sequence,
                            config["probe_timeout"], target, directory.parent, config["mode"] == "external")
                        append_json(directory / "probe-schedule.jsonl", {"time": utc(), "target_epoch": target,
                                    "sequence": sequence, "basis_event": events[-1]})
                else:
                    sequence += 1
                    pending_probe = probe_executor.submit(probe, oc, arm, pod_name, sequence, config["probe_timeout"])
            if now - last_heartbeat >= 60:
                progress(directory, "observing", resyncs=len(events), required=config["cycles"], measurement_phase=phase)
                print(f"{utc()} {arm['name']}: {len(events)}/{config['cycles']} observed Route resyncs; phase={phase}", flush=True)
                last_heartbeat = now
                current = pod(oc, arm)
                if current["metadata"]["uid"] != router_pod["metadata"]["uid"] or current["status"]["containerStatuses"][0].get("restartCount", 0):
                    raise RuntimeError("router pod was replaced or restarted during measurement")
            if covered and pending_probe is None:
                break
            if now > deadline:
                raise RuntimeError(f"only {len(events)} Route resyncs observed before timeout; no timing-based pass is inferred")
            time.sleep(max(0, config["sample_seconds"] - (time.monotonic() - tick)))
        snapshot_routes(oc, arm, directory / "routes-after.json")
        snapshot_cgroup(oc, pod_name, directory / "cgroup-after.json")
        final_routes = json.loads((directory / "routes-after.json").read_text())["items"]
        if len(final_routes) != config["count"] or not all(admitted(r) for r in final_routes):
            raise RuntimeError("bulk routes disappeared or lost admission during measurement")
        final_pod = pod(oc, arm)
        write_json(directory / "pod-end.json", final_pod)
        if final_pod["metadata"]["uid"] != router_pod["metadata"]["uid"] or final_pod["status"]["containerStatuses"][0].get("restartCount", 0):
            raise RuntimeError("router pod was replaced or restarted at measurement completion")
        write_json(directory / "coverage.json", {"route_resyncs": events, "quiet_end_epoch": quiet_end,
                                                "completed": True, "finished": utc(),
                                                "excluded_resyncs": sorted(excluded_groups),
                                                "reused_quiet_window": reused_quiet})
        progress(directory, "completed", resyncs=len(events))
    finally:
        probe_executor.shutdown(wait=True, cancel_futures=True)
        for process in processes:
            stop(process)
        for stream in streams:
            stream.close()


def json_lines(path):
    """Load line-oriented observations, including an empty interrupted run."""
    return [json.loads(line) for line in path.read_text().splitlines() if line.strip()] if path.exists() else []


def metric_delta(samples, name):
    """Keep unavailable and reset counters distinct from measured zero."""
    if len(samples) < 2 or any(name not in s["metrics"] for s in samples):
        return None
    values = [s["metrics"][name] for s in samples]
    return values[-1] - values[0] if all(b >= a for a, b in zip(values, values[1:])) else None


def counter_total(samples, prefix):
    """Sum labelled counters only when their complete time series are present."""
    names = {name for sample in samples for name in sample["metrics"] if name.startswith(prefix)}
    if not names:
        return None
    deltas = [metric_delta(samples, name) for name in names]
    return sum(deltas) if all(delta is not None for delta in deltas) else None


def summarize(root):
    """Report measurements and coverage without inventing performance thresholds."""
    config = json.loads((root / "run.json").read_text())
    report = {"mode": config["mode"], "bulk_routes": config["count"], "resync_seconds": config["resync_seconds"], "arms": {}}
    for arm in config["arms"]:
        directory = root / arm["name"]
        samples, probes = json_lines(directory / "samples.jsonl"), json_lines(directory / "probes.jsonl")
        coverage = json.loads((directory / "coverage.json").read_text()) if (directory / "coverage.json").exists() else {"completed": False}
        quiet_end = coverage.get("quiet_end_epoch")
        quiet = samples if not config.get("probe_interval") else (
            [s for s in samples if s["epoch"] <= quiet_end] if quiet_end is not None else [s for s in samples if s["phase"] == "quiet"])
        cores = [(b["metrics"]["process_cpu_seconds_total"] - a["metrics"]["process_cpu_seconds_total"]) / (b["epoch"] - a["epoch"])
                 for a, b in zip(samples, samples[1:]) if b["epoch"] > a["epoch"]
                 and b["metrics"].get("process_cpu_seconds_total", -1) >= a["metrics"].get("process_cpu_seconds_total", 0)]
        before, after = directory / "routes-before.json", directory / (
            "routes-quiet-end.json" if config.get("probe_interval") else "routes-after.json")
        changes = None
        if before.exists() and after.exists():
            versions = {r["metadata"]["name"]: r["metadata"]["resourceVersion"] for r in json.loads(before.read_text())["items"]}
            changes = sum(versions.get(r["metadata"]["name"]) != r["metadata"]["resourceVersion"]
                          for r in json.loads(after.read_text())["items"])
        cgroup_delta = None
        cgroup_before, cgroup_after = directory / "cgroup-before.json", directory / (
            "cgroup-quiet-end.json" if config.get("probe_interval") else "cgroup-after.json")
        if cgroup_before.exists() and cgroup_after.exists():
            a = json.loads(cgroup_before.read_text())["cpu_stat"]
            b = json.loads(cgroup_after.read_text())["cpu_stat"]
            if a is not None and b is not None:
                cgroup_delta = {name: b[name] - a[name] for name in ("usage_usec", "nr_throttled", "throttled_usec")
                                if name in a and name in b and b[name] >= a[name]}
        report["arms"][arm["name"]] = {
            "image": arm["image"], "coverage": coverage,
            "startup": json.loads((directory / "startup.json").read_text()) if (directory / "startup.json").exists() else None,
            "pre_observation_router_cpu_seconds": samples[0]["metrics"].get("process_cpu_seconds_total") if samples else None,
            "samples": len(samples), "peak_sampled_router_cpu_cores": max(cores, default=None),
            "peak_sampled_router_rss_bytes": max((s["metrics"]["process_resident_memory_bytes"] for s in samples
                                                  if "process_resident_memory_bytes" in s["metrics"]), default=None),
            "quiet_reload_delta": metric_delta(quiet, "template_router_reload_seconds_count"),
            "quiet_gc_cycles": metric_delta(quiet, "go_gc_duration_seconds_count"),
            "quiet_gc_pause_seconds": metric_delta(quiet, "go_gc_duration_seconds_sum"),
            "quiet_allocation_bytes": metric_delta(quiet, "go_memstats_alloc_bytes_total"),
            "quiet_container_cpu_stat_delta": cgroup_delta,
            "quiet_router_rest_client_requests": counter_total(quiet, "rest_client_requests_total"),
            "bulk_route_versions_changed_in_quiet_window": changes,
            "probe_count": len(probes),
            "failed_probe_count": sum(bool(p.get("failed_stages")) for p in probes),
            "certificate_probe_count": sum("certificate_change" in p for p in probes),
            "failed_certificate_probe_count": sum(bool(p.get("certificate_change", {}).get("failed_stages")) for p in probes),
            "probe_transport_error_count": sum(len(p.get("transport_errors", [])) for p in probes),
            "observer_reconnections": len(json_lines(directory / "stream-restarts.jsonl")),
            "observer_startup_failures": len(json_lines(directory / "stream-startup-failures.jsonl")),
            "unobserved_resync_groups": len(json_lines(directory / "resync-observation-gaps.jsonl")),
            "metric_gap_count": len(json_lines(directory / "metric-gaps.jsonl")),
            "max_probe_seconds": {key: max((p[key] for p in probes if p.get(key) is not None), default=None)
                                  for key in ("status_seconds", "route_config_seconds", "endpoint_config_seconds")},
        }
    write_json(root / "summary.json", report)
    return report


def apply_external_workload(oc, files, directory, workers):
    """Finish Secret creation before sending external Routes to admission."""
    stages = directory / "creation-stages"
    stages.mkdir(exist_ok=True)
    batches = {"Secret": [], "Route": []}
    for number, path in enumerate(files):
        objects = json.loads(path.read_text())["items"]
        setup = [obj for obj in objects if obj["kind"] not in batches]
        if setup:
            oc.apply(setup)
        for kind in batches:
            selected = [obj for obj in objects if obj["kind"] == kind]
            if selected:
                destination = stages / f"{kind.lower()}-{number:04d}.json"
                write_json(destination, {"apiVersion": "v1", "kind": "List", "items": selected})
                batches[kind].append(destination)
    for kind in ("Secret", "Route"):
        if kind == "Route":
            # API admission observes Secrets through a watch cache. Keeping
            # creation phases separate also gives that cache time to catch up.
            time.sleep(2)
        apply_workload(oc, batches[kind], directory, workers, creation_stage=kind.lower())


def apply_workload(oc, files, directory, workers, creation_stage=None):
    """Apply setup first, then independent batches with bounded concurrency."""
    def applied(count):
        progress(directory, "creating_workload", batches_applied=count, batches_total=len(files),
                 apply_workers=workers, creation_stage=creation_stage)
        if count == 1 or count % 10 == 0 or count == len(files):
            print(f"{utc()} {directory.name}: applied {creation_stage or 'workload'} batch {count}/{len(files)}", flush=True)

    oc.apply(json.loads(files[0].read_text())["items"])
    applied(1)
    if workers == 1:
        for count, path in enumerate(files[1:], 2):
            oc.apply(json.loads(path.read_text())["items"])
            applied(count)
        return
    executor = ThreadPoolExecutor(max_workers=workers)
    try:
        pending = [executor.submit(oc.apply, json.loads(path.read_text())["items"]) for path in files[1:]]
        for count, future in enumerate(as_completed(pending), 2):
            future.result()
            applied(count)
    finally:
        executor.shutdown(wait=True, cancel_futures=True)


def execute_run(oc, config, root):
    """Execute new or resumed arms with common validation and error capture."""
    try:
        existing = set(config.get("resume_existing_pods", {})) | set(config.get("reused_completed_arms", []))
        preflight(oc, config, root, {a["namespace"] for a in config["arms"] if a["name"] in existing})
        for arm in config["arms"]:
            directory = root / arm["name"]
            if arm["name"] in config.get("reused_completed_arms", []):
                cleanup_arm(oc, arm, config)
                continue
            print(f"{utc()} preparing {arm['name']}: {arm['image']}", flush=True)
            if arm["name"] not in config.get("resume_existing_pods", {}):
                files = sorted(directory.glob("workload-*.json"))
                first = json.loads(files[0].read_text())["items"]
                oc.apply(first[:1])
                if config["mode"] == "external":
                    # Admission checks both Secret existence and the router's
                    # permissions, even for a dry-run Route.
                    oc.apply([obj for obj in first if obj["kind"] in ("Role", "RoleBinding")]
                             + [next(obj for obj in first if obj["kind"] == "Secret")])
                    check_external_field(oc, arm, config)
                apply = apply_external_workload if config["mode"] == "external" else apply_workload
                apply(oc, files, directory, config.get("apply_workers", 1))
                time.sleep(config["settle_seconds"])
            else:
                print(f"{utc()} resuming {arm['name']} on its original pod; starting a new observation window", flush=True)
            measure(oc, arm, config, directory)
            # Only one standalone router is active at a time. Keep manifests and
            # local evidence; remove the completed arm before the next workload.
            cleanup_arm(oc, arm, config)
        write_json(root / "managed-router-after.json", oc.get("deployment", "router-default", "-n", ROUTER_NAMESPACE))
    except BaseException as error:
        write_json(root / "failure.json", {"time": utc(), "error": str(error)})
        for arm in config["arms"]:
            directory = root / arm["name"]
            for filename, arguments in (("events.json", ["events", "-n", ROUTER_NAMESPACE]),
                                        ("pods-failure.json", ["pods", "-n", ROUTER_NAMESPACE, "-l", f"app={arm['deployment']}"])):
                try:
                    write_json(directory / filename, oc.get(*arguments))
                except (RuntimeError, OSError, subprocess.SubprocessError):
                    pass
            try:
                (directory / "router-failure.log").write_text(oc.run("logs", "-n", ROUTER_NAMESPACE,
                        "deployment/" + arm["deployment"], "-c", "router", "--timestamps=true"))
            except (RuntimeError, OSError, subprocess.SubprocessError):
                pass
        print(f"Test incomplete; resources retained. Use the cleanup command documented in hack/router-resync-test.md with results directory {root}", file=sys.stderr)
        raise
    finally:
        summarize(root)
        print(f"Results: {root}", flush=True)


def run(args):
    """Run both images sequentially, preserving evidence and failed resources."""
    config = render(args)
    execute_run(OC(args.context), config, Path(config["results_dir"]))


def reuse_completed_quiet(previous, destination, config):
    """Carry an observed quiet cycle and its evidence into a guarded resume."""
    if config["cycles"] < 2 or not config["probe_interval"]:
        raise RuntimeError("quiet-window reuse requires a quiet cycle followed by a probe cycle")
    samples = [s for s in json_lines(previous / "samples.jsonl") if s["phase"] == "quiet"]
    required = ("observation.json", "router.log", "routes-before.json", "routes-quiet-end.json",
                "cgroup-before.json", "cgroup-quiet-end.json")
    if len(samples) < 2 or not all((previous / name).exists() for name in required):
        raise RuntimeError("cannot reuse quiet window: completed quiet artifacts are missing")
    observation = json.loads((previous / "observation.json").read_text())
    events = [e for e in resyncs((previous / "router.log").read_text())
              if observation["started_epoch"] <= e["epoch"] <= samples[-1]["epoch"] - config["tail_seconds"]]
    if not events:
        raise RuntimeError("cannot reuse quiet window: no complete observed group and tail")
    event = events[0]
    if not resync_has_samples(event, [s["epoch"] for s in samples], config["sample_seconds"]):
        raise RuntimeError("cannot reuse quiet window: metrics do not bracket the resync")
    for name in ("routes-before.json", "routes-quiet-end.json"):
        routes = json.loads((previous / name).read_text())["items"]
        if len(routes) != config["count"] or not all(admitted(r) for r in routes):
            raise RuntimeError("cannot reuse quiet window: bulk admission was incomplete")
    for name in required[2:]:
        shutil.copy2(previous / name, destination / name)
    for sample in samples:
        append_json(destination / "samples.jsonl", sample)
    for name in ("stream-restarts.jsonl", "metric-gaps.jsonl"):
        for record in json_lines(previous / name):
            if epoch(record["time"]) <= samples[-1]["epoch"]:
                append_json(destination / name, record)
    reused = {"source_results": str(previous), "started_epoch": observation["started_epoch"],
              "quiet_end_epoch": samples[-1]["epoch"], "route_resyncs": [event],
              "pod_uid": json.loads((previous / "pod-start.json").read_text())["metadata"]["uid"]}
    write_json(destination / "reused-quiet.json", reused)
    return reused


def original_pod_evidence(previous, config):
    """Recover startup identity from a failure snapshot without redeploying."""
    original = previous / "pod-start.json"
    if original.exists():
        return json.loads(original.read_text()), False
    failure = previous / "pods-failure.json"
    if not failure.exists():
        return None, False
    pods = [p for p in json.loads(failure.read_text()).get("items", [])
            if not p["metadata"].get("deletionTimestamp")]
    if not pods:
        return None, False
    if len(pods) != 1:
        raise RuntimeError("cannot resume startup: failure snapshot has multiple router pods")
    check_owned(pods[0], config)
    if any(c.get("restartCount", 0) for c in pods[0].get("status", {}).get("containerStatuses", [])):
        raise RuntimeError("cannot resume startup: router had restarted in failure snapshot")
    return pods[0], True


def resume(args):
    """Resume unfinished arms on the same cluster into fresh result storage."""
    source, root, oc = Path(args.from_results).resolve(), Path(args.results_dir).resolve(), OC(args.context)
    config = json.loads((source / "run.json").read_text())
    if not config.get("server") or oc.server() != config["server"]:
        raise RuntimeError("cannot resume: context server does not match the recorded cluster")
    root.mkdir(parents=True, exist_ok=True)
    if any(root.iterdir()):
        raise RuntimeError("resume results directory must be empty")
    config.update(results_dir=str(root), context=args.context, command="resume", resumed_from=str(source), resumed_at=utc(),
                  source_harness_sha256=config.get("harness_sha256"),
                  harness_sha256=hashlib.sha256(Path(__file__).read_bytes()).hexdigest(),
                  resume_existing_pods={}, resume_startup_pods=[], reused_completed_arms=[], reused_quiet_windows={})
    for filename in ("tls.crt", "tls.key", "tls-rotation.crt", "tls-rotation.key"):
        if (source / filename).exists():
            shutil.copy2(source / filename, root / filename)
    for arm in config["arms"]:
        previous, destination = source / arm["name"], root / arm["name"]
        coverage = previous / "coverage.json"
        if coverage.exists() and json.loads(coverage.read_text()).get("completed"):
            shutil.copytree(previous, destination)
            config["reused_completed_arms"].append(arm["name"])
            continue
        destination.mkdir()
        for path in list(previous.glob("workload-*.json")) + [previous / "router.json", previous / "startup.json", previous / "pod-start.json"]:
            if path.exists():
                shutil.copy2(path, destination / path.name)
        original_pod, startup_failed = original_pod_evidence(previous, config)
        if original_pod is not None:
            config["resume_existing_pods"][arm["name"]] = original_pod["metadata"]["uid"]
            if startup_failed:
                config["resume_startup_pods"].append(arm["name"])
                write_json(destination / "pod-start.json", original_pod)
                write_json(destination / "startup-recovery.json", {"source": str(previous / "pods-failure.json"),
                           "pod_uid": original_pod["metadata"]["uid"], "startup_metrics": None,
                           "reason": "startup interrupted before readiness; retain same pod and begin fresh observation"})
            if getattr(args, "reuse_quiet_window", False):
                config["reused_quiet_windows"][arm["name"]] = reuse_completed_quiet(previous, destination, config)
    write_json(root / "run.json", config)
    execute_run(oc, config, root)


def cleanup(args):
    """Use saved ownership and cluster identity before deleting a failed run."""
    root, oc = Path(args.results_dir).resolve(), OC(args.context)
    config = json.loads((root / "run.json").read_text())
    if not config.get("server") or oc.server() != config["server"]:
        raise RuntimeError("context server does not match the recorded cluster")
    for arm in config["arms"]:
        cleanup_arm(oc, arm, config)


def positive(value):
    """Validate count and timing arguments before rendering any resources."""
    number = int(value)
    if number <= 0:
        raise argparse.ArgumentTypeError("must be positive")
    return number


def main(argv=None):
    """Expose offline rendering, execution, cleanup, and artifact summaries."""
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    for command in ("render", "run"):
        sub = commands.add_parser(command)
        sub.add_argument("--results-dir", required=True)
        sub.add_argument("--baseline-image", required=True)
        sub.add_argument("--candidate-image", required=True)
        sub.add_argument("--baseline-source", help="source commit used to build the baseline image")
        sub.add_argument("--candidate-source", help="source commit used to build the candidate image")
        sub.add_argument("--mode", choices=("plain", "inline", "external"), default="plain")
        sub.add_argument("--count", type=positive, default=2000)
        sub.add_argument("--apply-workers", type=positive, default=1, help="concurrent workload-creation batches; setup completes first")
        sub.add_argument("--order", choices=("baseline,candidate", "candidate,baseline"), default="baseline,candidate")
        sub.add_argument("--resync-seconds", type=positive, default=1800)
        sub.add_argument("--cycles", type=positive, default=2)
        sub.add_argument("--sample-seconds", type=positive, default=5)
        sub.add_argument("--settle-seconds", type=positive, default=30)
        sub.add_argument("--tail-seconds", type=positive, default=60)
        sub.add_argument("--probe-interval", type=int, default=30, help="seconds; 0 disables change probes")
        sub.add_argument("--probe-at-resync", action="store_true",
                         help="schedule changes at the next refresh predicted from a complete observed group")
        sub.add_argument("--probe-timeout", type=positive, default=120)
        sub.add_argument("--startup-timeout", type=positive, default=1200)
        sub.add_argument("--arch", default="amd64", choices=("amd64", "arm64"))
        sub.add_argument("--node", help="pin both routers to this kubernetes.io/hostname")
        sub.add_argument("--cluster-observer", action="store_true", help="run only inside a Job, using direct pod observations")
        sub.add_argument("--cpu-request", default="500m")
        sub.add_argument("--cpu-limit", default="2")
        sub.add_argument("--memory-request", default="512Mi")
        sub.add_argument("--memory-limit", default="2Gi")
        if command == "run":
            sub.add_argument("--context", required=True)
            sub.set_defaults(function=run)
        else:
            sub.set_defaults(function=lambda args: print(f"Manifests: {render(args)['results_dir']}"))
    sub = commands.add_parser("cleanup")
    sub.add_argument("--context", required=True)
    sub.add_argument("--results-dir", required=True)
    sub.set_defaults(function=cleanup)
    sub = commands.add_parser("resume")
    sub.add_argument("--context", required=True)
    sub.add_argument("--reuse-quiet-window", action="store_true",
                     help="reuse a completed quiet cycle, then observe only unfinished probe-cycle coverage")
    sub.add_argument("--from-results", required=True)
    sub.add_argument("--results-dir", required=True)
    sub.set_defaults(function=resume)
    sub = commands.add_parser("summarize")
    sub.add_argument("--results-dir", required=True)
    sub.set_defaults(function=lambda args: print(json.dumps(summarize(Path(args.results_dir).resolve()), indent=2)))
    args = parser.parse_args(argv)
    if getattr(args, "probe_interval", 0) < 0:
        parser.error("--probe-interval must be nonnegative")
    if getattr(args, "probe_at_resync", False) and (args.cycles < 2 or args.probe_interval == 0):
        parser.error("--probe-at-resync requires at least two cycles and enabled probes")
    if getattr(args, "command", None) in ("render", "run"):
        for image in (args.baseline_image, args.candidate_image):
            if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9./:@_-]*", image):
                parser.error("image references must be nonempty and contain no whitespace or shell syntax")
        if args.command == "run" and not shutil.which("oc"):
            parser.error("oc must be installed")
        if args.mode != "plain" and not os.environ.get("RESYNC_CERT_GENERATOR") and not shutil.which("openssl"):
            parser.error("openssl must be installed for certificate workloads")
    try:
        args.function(args)
    except KeyboardInterrupt:
        parser.exit(130, "interrupted\n")
    except (RuntimeError, ValueError, subprocess.SubprocessError, OSError) as error:
        parser.exit(1, f"error: {error}\n")


if __name__ == "__main__":
    def terminate(signum, frame):
        """Allow finally blocks to stop child processes on termination."""
        raise SystemExit(128 + signum)

    signal.signal(signal.SIGTERM, terminate)
    main()
