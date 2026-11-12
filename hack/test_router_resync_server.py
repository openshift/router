"""Verify server identity, durable storage and autonomous execution boundaries."""

import importlib.util
import json
from pathlib import Path
import tempfile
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

    def test_predecessor_gate_requires_exact_owned_success(self):
        expected = {"uid": "original", "namespace": "control"}
        job = {"metadata": {"uid": "original", "labels": {"router-resync-controller": "control"}}, "status": {}}
        self.assertFalse(SERVER.predecessor_complete(job, expected))
        job["status"]["conditions"] = [{"type": "Complete", "status": "True"}]
        self.assertTrue(SERVER.predecessor_complete(job, expected))
        job["metadata"]["uid"] = "replacement"
        with self.assertRaisesRegex(RuntimeError, "identity or ownership"):
            SERVER.predecessor_complete(job, expected)
        job["metadata"]["uid"] = "original"
        job["status"]["conditions"] = [{"type": "Failed", "status": "True"}]
        with self.assertRaisesRegex(RuntimeError, "preceding test Job failed"):
            SERVER.predecessor_complete(job, expected)

    def test_real_interval_stage_can_require_two_cycles_and_longer_observations(self):
        options = SERVER.stage_options({"cycles": 2, "sample_seconds": 2, "tail_seconds": 60, "probe_timeout": 120})
        values = dict(zip(options[::2], options[1::2]))
        self.assertEqual(values["--cycles"], "2")
        self.assertEqual(values["--sample-seconds"], "2")
        self.assertEqual(values["--tail-seconds"], "60")
        self.assertEqual(values["--probe-timeout"], "120")
        self.assertEqual(dict(zip(SERVER.stage_options({})[::2], SERVER.stage_options({})[1::2]))["--cycles"], "3")
        with self.assertRaisesRegex(RuntimeError, "invalid positive"):
            SERVER.stage_options({"cycles": 0})

    def test_unchanged_workload_profile_disables_all_mutation_probes(self):
        stage = {"probe_interval": 0, "probe_at_resync": False}
        self.assertEqual(SERVER.probe_flags(stage), [])
        options = SERVER.stage_options(stage)
        self.assertEqual(dict(zip(options[::2], options[1::2]))["--probe-interval"], "0")
        self.assertEqual(SERVER.probe_flags({}), ["--probe-at-resync"])
        with self.assertRaisesRegex(RuntimeError, "must be boolean"):
            SERVER.probe_flags({"probe_at_resync": "false"})

    def test_resume_requires_failed_matching_server_comparison(self):
        stage = {"mode": "plain", "count": 10000, "resync_seconds": 60}
        images = {"baseline": {"reference": "original"}, "candidate": {"reference": "pr881"}}
        config = {**stage, "cluster_observer": True, "arms": [{"name": name, "image": image["reference"]}
                                                             for name, image in images.items()]}
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            source = root / "plain-10000"
            source.mkdir()
            (source / "run.json").write_text(json.dumps(config))
            (root / "server-state.json").write_text(json.dumps({"status": "running"}))
            with self.assertRaisesRegex(RuntimeError, "not failed"):
                SERVER.resume_command(source, root / "new", stage, images)
            (root / "server-state.json").write_text(json.dumps({"status": "failed"}))
            with self.assertRaisesRegex(RuntimeError, "does not match"):
                SERVER.resume_command(source, root / "new", {**stage, "count": 2000}, images)
            command = SERVER.resume_command(source, root / "new", stage, images)
            self.assertIn("resume", command)
            self.assertIn("--reuse-quiet-window", command)
            self.assertNotIn("run", command)


if __name__ == "__main__":
    unittest.main()
