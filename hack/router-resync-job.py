#!/usr/bin/env python3
"""Render an autonomous resync Job with durable storage and pod-local identity."""

import argparse
import json
from pathlib import Path


def resources(namespace, runner_image, runner_node, plan):
    """Keep administrative access and storage scoped to an explicit test coordinator."""
    if runner_node == plan["router_node"]:
        raise ValueError("coordinator must run on a different worker from the router")
    labels = {"router-resync-controller": namespace}
    def meta(name, namespaced=True):
        value = {"name": name, "labels": labels}
        if namespaced:
            value["namespace"] = namespace
        return value
    return {"apiVersion": "v1", "kind": "List", "items": [
        {"apiVersion": "v1", "kind": "Namespace", "metadata": meta(namespace, False)},
        {"apiVersion": "v1", "kind": "ServiceAccount", "metadata": meta("runner")},
        # Existing harness preflight requires cluster-admin. No user credentials
        # enter the pod; this binding is removed after evidence is retrieved.
        {"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRoleBinding", "metadata": meta(namespace, False),
         "roleRef": {"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": "cluster-admin"},
         "subjects": [{"kind": "ServiceAccount", "namespace": namespace, "name": "runner"}]},
        {"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": meta("results"),
         "spec": {"accessModes": ["ReadWriteOnce"], "storageClassName": "gp3-csi", "resources": {"requests": {"storage": "10Gi"}}}},
        {"apiVersion": "v1", "kind": "ConfigMap", "metadata": meta("plan"), "data": {"plan.json": json.dumps(plan, indent=2)}},
        {"apiVersion": "batch/v1", "kind": "Job", "metadata": meta("experiment"),
         "spec": {"backoffLimit": 0, "activeDeadlineSeconds": 10800,
                  "template": {"metadata": {"labels": labels}, "spec": {
                      "restartPolicy": "Never", "serviceAccountName": "runner", "terminationGracePeriodSeconds": 30,
                      "nodeSelector": {"kubernetes.io/arch": "amd64", "kubernetes.io/hostname": runner_node},
                      "containers": [{"name": "runner", "image": runner_image, "imagePullPolicy": "Always",
                                      "command": ["python3", "-u", "/opt/resync/router-resync-server.py"],
                                      "env": [{"name": "RUNNER_NODE", "valueFrom": {"fieldRef": {"fieldPath": "spec.nodeName"}}}],
                                      "resources": {"requests": {"cpu": "1", "memory": "1Gi"}, "limits": {"cpu": "4", "memory": "2Gi"}},
                                      "securityContext": {"allowPrivilegeEscalation": False, "runAsNonRoot": True,
                                                          "capabilities": {"drop": ["ALL"]}, "seccompProfile": {"type": "RuntimeDefault"}},
                                      "volumeMounts": [{"name": "results", "mountPath": "/results"},
                                                       {"name": "plan", "mountPath": "/plan", "readOnly": True}]}],
                      "volumes": [{"name": "results", "persistentVolumeClaim": {"claimName": "results"}},
                                  {"name": "plan", "configMap": {"name": "plan"}}]}}}}
    ]}


def main():
    """Render reviewable bootstrap resources without contacting Kubernetes."""
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--namespace", required=True)
    parser.add_argument("--runner-image", required=True)
    parser.add_argument("--runner-node", required=True)
    parser.add_argument("--plan", required=True)
    args = parser.parse_args()
    print(json.dumps(resources(args.namespace, args.runner_image, args.runner_node,
                               json.loads(Path(args.plan).read_text())), indent=2))


if __name__ == "__main__":
    main()
