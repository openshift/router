"""Verify server identity, durable storage and autonomous execution boundaries."""

import importlib.util
from pathlib import Path
import unittest


def load(name, filename):
    """Load a standalone harness module without running its entry point."""
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(filename))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


SERVER = load("resync_server", "router-resync-server.py")
JOB = load("resync_job", "router-resync-job.py")


class ServerJobTests(unittest.TestCase):
    """Check isolation and credentials at the Kubernetes execution boundary."""

    def test_serviceaccount_token_is_referenced_not_copied(self):
        config = SERVER.kubeconfig()
        self.assertEqual(config["clusters"][0]["cluster"]["server"], "https://kubernetes.default.svc")
        user = config["users"][0]["user"]
        self.assertEqual(set(user), {"tokenFile"})
        self.assertTrue(user["tokenFile"].startswith("/var/run/secrets/"))

    def test_job_is_not_retried_and_results_outlive_it(self):
        items = JOB.resources("rr-control", "test@sha256:abc", "worker-2", {"router_node": "worker-1"})["items"]
        job = next(item for item in items if item["kind"] == "Job")
        spec = job["spec"]
        self.assertEqual(spec["backoffLimit"], 0)
        pod = spec["template"]["spec"]
        self.assertEqual(pod["restartPolicy"], "Never")
        self.assertNotIn("hostNetwork", pod)
        self.assertEqual(pod["nodeSelector"]["kubernetes.io/hostname"], "worker-2")
        self.assertIn({"name": "results", "persistentVolumeClaim": {"claimName": "results"}}, pod["volumes"])
        pvc = next(item for item in items if item["kind"] == "PersistentVolumeClaim")
        self.assertNotIn("ownerReferences", pvc["metadata"])
        binding = next(item for item in items if item["kind"] == "ClusterRoleBinding")
        self.assertEqual(binding["subjects"], [{"kind": "ServiceAccount", "namespace": "rr-control", "name": "runner"}])

    def test_controller_cannot_compete_on_router_worker(self):
        with self.assertRaisesRegex(ValueError, "different worker"):
            JOB.resources("rr-control", "image", "worker-1", {"router_node": "worker-1"})


if __name__ == "__main__":
    unittest.main()
