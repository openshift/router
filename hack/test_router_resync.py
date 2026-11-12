"""Offline tests for manifest isolation and resync evidence interpretation."""

import argparse
import importlib.util
import io
import json
from pathlib import Path
import subprocess
import tempfile
import threading
import unittest
from unittest import mock


SPEC = importlib.util.spec_from_file_location("router_resync", Path(__file__).with_name("router-resync-test.py"))
HARNESS = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(HARNESS)


def configuration(**overrides):
    """Supply a small, deterministic test run."""
    values = dict(run_id="rr-unit", baseline_image="example.test/router:base",
                  candidate_image="example.test/router:head", mode="plain", count=3,
                  order="baseline,candidate", resync_seconds=1800, cycles=2,
                  sample_seconds=5, settle_seconds=30, tail_seconds=60,
                  probe_interval=30, probe_timeout=120, startup_timeout=1200,
                  arch="amd64", node=None, cpu_request="500m", cpu_limit="2",
                  memory_request="512Mi", memory_limit="2Gi")
    values.update(overrides)
    return values


class ManifestTests(unittest.TestCase):
    """Exercise generated API objects rather than relying on a cluster."""

    def test_server_observer_preserves_router_arguments_and_resources(self):
        arm = dict(namespace="test", deployment="test", image="example.test/router:base")
        original = HARNESS.infrastructure(arm, configuration())[1]["spec"]["template"]["spec"]["containers"][0]
        server = HARNESS.infrastructure(arm, configuration(cluster_observer=True))[1]["spec"]["template"]["spec"]["containers"][0]
        self.assertEqual(server["command"], ["/usr/local/bin/resync-agent", "run", "/usr/bin/openshift-router"])
        self.assertEqual(server["args"], original["args"])
        self.assertEqual(server["resources"], original["resources"])
        self.assertIn({"name": "RESYNC_TEST_NAMESPACE", "value": "test"}, server["env"])

    def test_generated_certificate_matches_both_workload_namespaces(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            HARNESS.create_certificate(root, ["first", "second"], "tls")
            for host in ("r-000000.first.example.test", "probe-2.second.example.test"):
                result = subprocess.run(["openssl", "x509", "-in", str(root / "tls.crt"),
                                         "-noout", "-checkhost", host], capture_output=True, text=True, check=True)
                self.assertIn("does match certificate", result.stdout)
            result = subprocess.run(["openssl", "x509", "-in", str(root / "tls.crt"),
                                     "-noout", "-checkhost", "wrong.example.test"], capture_output=True, text=True)
            self.assertIn("does NOT match", result.stdout)

    def test_plain_workload_has_no_certificates_or_secret_rbac(self):
        objects = list(HARNESS.workload("rr-unit-baseline", configuration()))
        self.assertEqual(sum(o["kind"] == "Route" for o in objects), 4)
        self.assertFalse(any(o["kind"] in ("Secret", "Role", "RoleBinding") for o in objects))
        for obj in objects:
            self.assertEqual(obj["metadata"]["labels"][HARNESS.LABEL], "rr-unit")
            if obj["kind"] == "Route":
                self.assertNotIn("tls", obj["spec"])

    def test_inline_and_external_are_separate_workloads(self):
        for mode in ("inline", "external"):
            with self.subTest(mode=mode):
                objects = list(HARNESS.workload("test", configuration(mode=mode), "cert", "key"))
                bulk = [o for o in objects if o["kind"] == "Route" and o["metadata"]["labels"]["workload"] == "bulk"]
                self.assertEqual(len(bulk), 3)
                secrets = [o for o in objects if o["kind"] == "Secret"]
                if mode == "inline":
                    self.assertFalse(secrets)
                    self.assertTrue(all(r["spec"]["tls"]["certificate"] == "cert" for r in bulk))
                else:
                    self.assertEqual(len(secrets), 3)
                    self.assertEqual({r["spec"]["tls"]["externalCertificate"]["name"] for r in bulk},
                                     {s["metadata"]["name"] for s in secrets})
                    self.assertTrue(all("certificate" not in r["spec"]["tls"] for r in bulk))

    def test_router_is_scoped_and_never_uses_host_network(self):
        config = configuration(node="worker-1")
        arm = dict(namespace="rr-unit-baseline", deployment="rr-unit-baseline", image="example.test/router:base")
        policy, deployment = HARNESS.infrastructure(arm, config)
        self.assertEqual(deployment["metadata"]["name"], "rr-unit-baseline")
        pod_spec = deployment["spec"]["template"]["spec"]
        self.assertNotIn("hostNetwork", pod_spec)
        self.assertEqual(pod_spec["nodeSelector"]["kubernetes.io/hostname"], "worker-1")
        args = pod_spec["containers"][0]["args"]
        self.assertIn("--namespace=rr-unit-baseline", args)
        self.assertIn("--resync-interval=1800s", args)
        self.assertIn("--vmodule=reflector=4", args)
        self.assertNotIn("--v=4", args)
        env = {item["name"]: item["value"] for item in pod_spec["containers"][0]["env"]}
        self.assertEqual(env["ROUTER_METRICS_HAPROXY_EXPORTED"], "4")
        self.assertEqual(policy["spec"]["podSelector"]["matchLabels"], {"app": arm["deployment"]})

    def test_deployment_cannot_expire_before_configured_startup_budget(self):
        arm = dict(namespace="test", deployment="test", image="example.test/router:base")
        for seconds in (10, 600, 1800):
            with self.subTest(seconds=seconds):
                _, deployment = HARNESS.infrastructure(arm, configuration(startup_timeout=seconds))
                deadline = deployment["spec"]["progressDeadlineSeconds"]
                self.assertGreater(deadline, seconds)
                self.assertGreaterEqual(deadline, 60)

    def test_render_is_offline_and_chunks_large_workloads(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary) / "render"
            args = argparse.Namespace(**configuration(results_dir=str(root), count=201))
            with mock.patch.object(HARNESS.subprocess, "run") as command:
                config = HARNESS.render(args)
            command.assert_not_called()
            self.assertEqual(len(config["arms"]), 2)
            namespaces = []
            for arm in config["arms"]:
                files = sorted((root / arm["name"]).glob("workload-*.json"))
                self.assertEqual(len(files), 3)
                objects = [obj for path in files for obj in json.loads(path.read_text())["items"]]
                self.assertEqual(sum(o["kind"] == "Route" for o in objects), 202)
                namespaces.append(objects[0]["metadata"]["name"])
            self.assertNotEqual(*namespaces)
            with self.assertRaisesRegex(RuntimeError, "must be empty"):
                HARNESS.render(args)

    def test_parallel_creation_finishes_setup_before_other_batches(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            files = []
            for number in range(5):
                path = directory / f'batch-{number}.json'
                HARNESS.write_json(path, {'items': [{'number': number}]})
                files.append(path)
            setup = threading.Event()
            barrier = threading.Barrier(2, timeout=2)
            seen = []
            lock = threading.Lock()
            def apply(items):
                number = items[0]['number']
                if number == 0:
                    setup.set()
                else:
                    self.assertTrue(setup.is_set())
                    barrier.wait()
                with lock:
                    seen.append(number)
            oc = mock.Mock()
            oc.apply.side_effect = apply
            with mock.patch('sys.stdout', new_callable=io.StringIO):
                HARNESS.apply_workload(oc, files, directory, 2)
            self.assertEqual(sorted(seen), list(range(5)))
            self.assertEqual(seen[0], 0)

    def test_external_creation_finishes_all_secrets_before_any_route(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            objects = list(HARNESS.workload("test", configuration(mode="external"), "cert", "key"))
            files = []
            for index in range(0, len(objects), 3):
                path = directory / f"batch-{index}.json"
                HARNESS.write_json(path, {"items": objects[index:index + 3]})
                files.append(path)
            seen = []
            secrets = set()
            def apply(batch):
                for obj in batch:
                    if obj["kind"] == "Route":
                        self.assertEqual(secrets, {"r-000000", "r-000001", "r-000002"})
                    if obj["kind"] == "Secret":
                        secrets.add(obj["metadata"]["name"])
                    seen.append((obj["kind"], obj["metadata"]["name"]))
            oc = mock.Mock()
            oc.apply.side_effect = apply
            with mock.patch.object(HARNESS.time, "sleep"), mock.patch('sys.stdout', new_callable=io.StringIO):
                HARNESS.apply_external_workload(oc, files, directory, 2)
            self.assertCountEqual(seen, [(o["kind"], o["metadata"]["name"]) for o in objects])


class EvidenceTests(unittest.TestCase):
    """Avoid treating elapsed time, absent data, or default admission as proof."""

    def test_refresh_probe_targets_skip_missed_and_previously_scheduled_groups(self):
        events = [{"epoch": 100.4, "first_marker_epoch": 100}]
        self.assertEqual(HARNESS.next_refresh_target(events, 60, set(), 120), 160)
        self.assertIsNone(HARNESS.next_refresh_target(events, 60, {160}, 120))
        self.assertIsNone(HARNESS.next_refresh_target(events, 60, set(), 161))
        self.assertIsNone(HARNESS.next_refresh_target([], 60, set(), 120))

    def test_certificate_rotation_checks_public_pem_and_served_certificate(self):
        oc = mock.Mock()
        cert = "-----BEGIN CERTIFICATE-----\npublic-signature\n-----END CERTIFICATE-----\n"
        with tempfile.TemporaryDirectory() as temporary, \
                mock.patch.object(HARNESS, "wait_until", side_effect=lambda p, *a: self.assertTrue(p())), \
                mock.patch.object(HARNESS, "served_certificate") as served:
            result = HARNESS.certificate_probe(oc, {"namespace": "test"}, "pod", cert, "private-fixture", 10, Path(temporary))
        patch, check = oc.run.call_args_list
        self.assertEqual(patch.args[:3], ("patch", "secret", "r-000000"))
        self.assertEqual(check.args[-2:], ("public-signature", "/var/lib/haproxy/router/certs/test:r-000000.pem"))
        self.assertNotIn("private-fixture", str(check))
        served.assert_called_once()
        self.assertFalse(result["failed_stages"])
        self.assertGreaterEqual(result["patch_ack_epoch"], result["patch_sent_epoch"])

    def test_certificate_file_timeout_does_not_skip_live_tls_check(self):
        with tempfile.TemporaryDirectory() as temporary, \
                mock.patch.object(HARNESS, "wait_until", side_effect=HARNESS.ObservationTimeout("file stale")), \
                mock.patch.object(HARNESS, "served_certificate") as served:
            result = HARNESS.certificate_probe(mock.Mock(), {"namespace": "test"}, "pod",
                "header\nsignature\nfooter", "key", 10, Path(temporary))
        served.assert_called_once()
        self.assertEqual(result["failed_stages"], ["certificate_config_seconds"])
        self.assertIsNotNone(result["certificate_served_seconds"])

    def test_certificate_transport_failure_is_distinct_from_convergence_timeout(self):
        oc = mock.Mock()
        oc.run.side_effect = HARNESS.ProbeTransportUnavailable("forward unavailable")
        with tempfile.TemporaryDirectory() as temporary:
            result = HARNESS.certificate_probe(oc, {"namespace": "test"}, "pod",
                "header\nsignature\nfooter", "key", 10, Path(temporary))
        self.assertIn("transport_error", result)
        self.assertNotIn("timeout_seconds", result)
        self.assertEqual(len(result["failed_stages"]), 2)

    def test_scheduled_probe_rotates_then_restores_fixture_on_following_cycle(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            for name in ("tls", "tls-rotation"):
                (root / (name + ".crt")).write_text(name + "-cert")
                (root / (name + ".key")).write_text(name + "-key")
            with mock.patch.object(HARNESS, "probe", return_value={}), \
                    mock.patch.object(HARNESS, "certificate_probe", return_value={}) as certificate, \
                    mock.patch.object(HARNESS.time, "sleep"):
                for sequence, expected in ((1, "tls-rotation-cert"), (2, "tls-cert")):
                    result = HARNESS.scheduled_probe(mock.Mock(), {"name": "baseline", "namespace": "test"},
                        "pod", sequence, 10, 100, root, True)
                    self.assertEqual(certificate.call_args.args[3], expected)
                    self.assertEqual(result["scheduled_epoch"], 100)

    def test_live_tls_check_requires_exact_public_certificate_for_route_sni(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            process = mock.Mock()
            process.poll.return_value = None
            oc = mock.Mock()
            def spawn(command, output, errors):
                output.write("Forwarding from 127.0.0.1:12345 -> 8443\n")
                output.flush()
                return process
            oc.spawn.side_effect = spawn
            connection = mock.MagicMock()
            context = mock.MagicMock()
            tls = context.wrap_socket.return_value.__enter__.return_value
            tls.getpeercert.return_value = b"new-certificate"
            with mock.patch.object(HARNESS.socket, "create_connection", return_value=connection), \
                    mock.patch.object(HARNESS.ssl, "SSLContext", return_value=context), \
                    mock.patch.object(HARNESS.ssl, "PEM_cert_to_DER_cert", return_value=b"new-certificate"), \
                    mock.patch.object(HARNESS, "stop") as stopped:
                HARNESS.served_certificate(oc, {"namespace": "test"}, "pod", "public-cert", 1, root)
            self.assertEqual(context.wrap_socket.call_args.kwargs["server_hostname"], "r-000000.test.example.test")
            stopped.assert_called_once_with(process)
            tls.getpeercert.return_value = b"old-certificate"
            with mock.patch.object(HARNESS.socket, "create_connection", return_value=connection), \
                    mock.patch.object(HARNESS.ssl, "SSLContext", return_value=context), \
                    mock.patch.object(HARNESS.ssl, "PEM_cert_to_DER_cert", return_value=b"new-certificate"), \
                    mock.patch.object(HARNESS, "stop"):
                with self.assertRaises(HARNESS.ObservationTimeout):
                    HARNESS.served_certificate(oc, {"namespace": "test"}, "pod", "public-cert", 0.01, root)

    def test_admission_requires_test_router_and_current_host(self):
        route = {"status": {"ingress": [{"routerName": "default", "host": "old",
                                        "conditions": [{"type": "Admitted", "status": "True"}]}]}}
        self.assertFalse(HARNESS.admitted(route))
        route["status"]["ingress"].append({"routerName": "resync-test", "host": "new",
                                            "conditions": [{"type": "Admitted", "status": "True"}]})
        self.assertTrue(HARNESS.admitted(route, "new"))
        self.assertFalse(HARNESS.admitted(route, "old"))

    def test_only_route_reflector_markers_count(self):
        log = '''2026-11-09T12:00:00Z I reflector.go:425] "Starting reflector" type="*v1.Route" reflector="factory.go:320"
2026-11-09T12:00:00Z I reflector.go:425] "Starting reflector" type="*v1.Service" reflector="service.go:33"
2026-11-09T12:30:00Z I reflector.go:527] "Forcing resync" reflector="service.go:33"
2026-11-09T12:30:01Z I reflector.go:527] "Forcing resync" reflector="factory.go:320"
2026-11-09T13:00:01Z I reflector.go:527] "Forcing resync" reflector="factory.go:320"
'''
        self.assertEqual([e["time"] for e in HARNESS.resyncs(log)],
                         ["2026-11-09T12:30:01Z", "2026-11-09T13:00:01Z"])
        self.assertEqual(HARNESS.resyncs(log.splitlines()[-1]), [])

    def test_quoted_klogr_fields_and_nanoseconds(self):
        log = '''2026-11-09T12:00:00.123456789Z "Starting reflector" "type"="*v1.Route" "reflector"="factory.go:320"
2026-11-09T12:30:00.123456789Z "Forcing resync" "reflector"="factory.go:320"'''
        self.assertEqual(len(HARNESS.resyncs(log)), 1)
        self.assertEqual(len(HARNESS.resyncs(log + '\n' + log.splitlines()[-1])), 1)

    def test_shared_client_go_reflector_names_require_complete_groups(self):
        starts = '\n'.join(f'2026-11-09T12:00:00Z "Starting reflector" type="*v1.{kind}" resyncPeriod="30s" reflector="reflector.go:343"'
                           for kind in ("Service", "Route", "EndpointSlice"))
        starts += '\n2026-11-09T12:00:01Z "Starting reflector" type="*v1.Secret" resyncPeriod="0s" reflector="reflector.go:343"'
        incomplete = '\n'.join(f'2026-11-09T12:00:30.{i}Z "Forcing resync" reflector="reflector.go:343"' for i in range(2))
        self.assertEqual(HARNESS.resyncs(starts + '\n' + incomplete), [])
        complete = '\n'.join(f'2026-11-09T12:01:00.{i}Z "Forcing resync" reflector="reflector.go:343"' for i in range(3))
        events = HARNESS.resyncs(starts + '\n' + incomplete + '\n' + complete)
        self.assertEqual(len(events), 1)
        self.assertEqual(events[0]["marker_count"], 3)
        self.assertIn("*v1.Route", events[0]["reflector_types"])

    def test_different_shared_periods_are_ambiguous(self):
        log = '''2026-11-09T12:00:00Z "Starting reflector" type="*v1.Route" resyncPeriod="30m" reflector="shared"
2026-11-09T12:00:00Z "Starting reflector" type="*v1.Service" resyncPeriod="30s" reflector="shared"'''
        with self.assertRaisesRegex(RuntimeError, "cannot distinguish"):
            HARNESS.resyncs(log)

    def test_resync_samples_bracket_the_entire_shared_group(self):
        event = {"epoch": 100.4, "first_marker_epoch": 100, "last_marker_epoch": 100.4}
        self.assertTrue(HARNESS.resync_has_samples(event, [99, 100.2, 101], 2))
        self.assertFalse(HARNESS.resync_has_samples(event, [100.2, 101], 2))

    def test_markers_inside_a_metrics_gap_are_not_observed_cycles(self):
        event = {"epoch": 1000}
        self.assertFalse(HARNESS.resync_has_samples(event, [980, 1020], 2))
        self.assertFalse(HARNESS.resync_has_samples(event, [999, 1000], 2))
        self.assertTrue(HARNESS.resync_has_samples(event, [999, 1001], 2))

    def test_metrics_preserve_labels_and_unknown_values(self):
        metrics = HARNESS.parse_metrics('''# HELP ignored
process_cpu_seconds_total 2.5
go_gc_duration_seconds{quantile="0.99"} 0.001
rest_client_requests_total{code="200",method="GET"} 3
haproxy_backend_connections_total{backend="bulk"} 99
go_invalid NaN
''')
        self.assertEqual(len(metrics), 3)
        self.assertEqual(metrics['go_gc_duration_seconds{quantile="0.99"}'], 0.001)

    def test_counter_resets_and_missing_series_are_unknown(self):
        def samples(*metrics):
            return [{"metrics": m} for m in metrics]
        self.assertEqual(HARNESS.metric_delta(samples({"n": 1}, {"n": 1}), "n"), 0)
        self.assertIsNone(HARNESS.metric_delta(samples({"n": 1}, {}), "n"))
        self.assertIsNone(HARNESS.metric_delta(samples({"n": 3}, {"n": 1}, {"n": 4}), "n"))
        self.assertIsNone(HARNESS.counter_total(samples({}, {}), "rest_client_requests_total"))

    def test_cgroup_data_and_unavailable_data_are_distinct(self):
        oc = mock.Mock()
        with tempfile.TemporaryDirectory() as temporary:
            path = Path(temporary) / "cpu.json"
            oc.run.return_value = 'usage_usec 100\nnr_throttled 2\nthrottled_usec 30\n'
            HARNESS.snapshot_cgroup(oc, "test-pod", path)
            self.assertEqual(json.loads(path.read_text())["cpu_stat"]["nr_throttled"], 2)
            oc.run.side_effect = RuntimeError("not available")
            HARNESS.snapshot_cgroup(oc, "test-pod", path)
            self.assertIsNone(json.loads(path.read_text())["cpu_stat"])

    def test_probe_reads_regexp_escaped_host_map_entries(self):
        oc = mock.Mock()
        oc.get.return_value = {"status": {"ingress": [{"routerName": "resync-test",
            "host": "probe-1.test.example.test", "conditions": [{"type": "Admitted", "status": "True"}]}]}}
        host_map = r'^probe-1\.test\.example\.test\.?(:[0-9]+)?(/.*)?$ be_http:test:probe'
        config = 'server probe 192.0.2.11:8080 weight 256'

        def run(*args, **kwargs):
            if args[0] == "exec":
                value, filename = args[-2:]
                body = host_map if filename.endswith("os_http_be.map") else config
                if value not in body:
                    raise RuntimeError("command terminated with exit code 1")
            return ""

        oc.run.side_effect = run
        with mock.patch.object(HARNESS, "wait_until", side_effect=lambda predicate, *args: self.assertTrue(predicate())):
            result = HARNESS.probe(oc, {"namespace": "test"}, "pod", 1, 10)
        self.assertEqual(result["sequence"], 1)

    def test_probe_status_timeout_preserves_configuration_observations(self):
        oc = mock.Mock()
        oc.get.return_value = {"status": {"ingress": []}}
        def wait(predicate, timeout, description, *args):
            if description == "probe route status":
                raise HARNESS.ObservationTimeout("not admitted")
            self.assertTrue(predicate())
        with mock.patch.object(HARNESS, "wait_until", side_effect=wait):
            result = HARNESS.probe(oc, {"namespace": "test"}, "pod", 1, 120)
        self.assertIsNone(result["status_seconds"])
        self.assertIsNotNone(result["route_config_seconds"])
        self.assertIsNotNone(result["endpoint_config_seconds"])
        self.assertEqual(result["failed_stages"], ["status_seconds"])
        self.assertEqual(result["timeout_seconds"], 120)
        self.assertEqual(result["route_at_timeout"], oc.get.return_value)

    def test_probe_does_not_hide_api_errors_as_observation_timeouts(self):
        oc = mock.Mock()
        oc.get.side_effect = RuntimeError("forbidden")
        with mock.patch.object(HARNESS, "wait_until", side_effect=lambda predicate, *args: predicate()):
            with self.assertRaisesRegex(RuntimeError, "forbidden"):
                HARNESS.probe(oc, {"namespace": "test"}, "pod", 1, 120)

    def test_resumed_probe_changes_the_existing_endpoint_address(self):
        oc = mock.Mock()
        oc.get.side_effect = lambda kind, *args: {"endpoints": [{"addresses": ["192.0.2.11"]}]} if kind == "endpointslice" else {}
        with mock.patch.object(HARNESS, "wait_until", return_value=None):
            HARNESS.probe(oc, {"namespace": "test"}, "pod", 17, 120)
        patches = [c for c in oc.run.call_args_list if c.args[:2] == ("patch", "endpointslice")]
        self.assertEqual(json.loads(patches[0].args[-1])["endpoints"][0]["addresses"], ["192.0.2.10"])

    def test_probe_retries_transient_exec_error_and_records_transport_delay(self):
        oc = mock.Mock()
        oc.get.return_value = {"status": {"ingress": [{"routerName": "resync-test",
            "host": "probe-1.test.example.test", "conditions": [{"type": "Admitted", "status": "True"}]}]}}
        failed = []
        def run(*args):
            if args[0] == "exec" and not failed:
                failed.append(True)
                raise RuntimeError("Unable to connect to the server: context deadline exceeded")
            return ""
        oc.run.side_effect = run
        with mock.patch.object(HARNESS, "wait_until", side_effect=lambda predicate, *args: self.assertTrue(predicate())), \
             mock.patch.object(HARNESS.time, "sleep"):
            result = HARNESS.probe(oc, {"namespace": "test"}, "pod", 1, 120)
        self.assertEqual(result["failed_stages"], [])
        self.assertEqual(len(result["transport_errors"]), 1)
        self.assertTrue(result["transport_errors"][0]["will_retry"])

    def test_exhausted_probe_transport_is_unknown_with_bounded_attempts(self):
        oc = mock.Mock()
        oc.get.side_effect = RuntimeError("context deadline exceeded")
        with mock.patch.object(HARNESS.time, "sleep"):
            result = HARNESS.probe(oc, {"namespace": "test"}, "pod", 1, 120)
        self.assertEqual(oc.get.call_count, 3)
        oc.run.assert_not_called()
        self.assertEqual(len(result["failed_stages"]), 3)
        self.assertEqual(len(result["transport_errors"]), 3)
        self.assertFalse(result["transport_errors"][-1]["will_retry"])
        self.assertIn("transport_error", result)
        self.assertNotIn("timeout_seconds", result)
        self.assertEqual(result["timed_out_stages"], [])

    def test_permission_error_is_not_retried_or_marked_as_transient(self):
        function = mock.Mock(side_effect=RuntimeError("forbidden"))
        events = []
        with self.assertRaisesRegex(RuntimeError, "forbidden"):
            HARNESS.probe_request(function, "get route", events)
        function.assert_called_once()
        self.assertEqual(events, [])

    def test_summary_separates_probe_reloads_and_marks_incomplete_arms(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            config = configuration(arms=[{"name": "baseline", "image": "base"}, {"name": "candidate", "image": "head"}])
            HARNESS.write_json(root / "run.json", config)
            for name in ("baseline", "candidate"):
                (root / name).mkdir()
            directory = root / "baseline"
            for stamp, phase, cpu, reloads in ((0, "quiet", 0, 1), (5, "quiet", 2, 1), (10, "probes", 3, 5)):
                HARNESS.append_json(directory / "samples.jsonl", {"epoch": stamp, "phase": phase,
                                    "metrics": {"process_cpu_seconds_total": cpu, "template_router_reload_seconds_count": reloads}})
            HARNESS.write_json(directory / "coverage.json", {"completed": True, "quiet_end_epoch": 5, "route_resyncs": [{"epoch": 4}]})
            report = HARNESS.summarize(root)
            self.assertEqual(report["arms"]["baseline"]["quiet_reload_delta"], 0)
            self.assertEqual(report["arms"]["baseline"]["peak_sampled_router_cpu_cores"], 0.4)
            self.assertIsNone(report["arms"]["baseline"]["peak_sampled_router_rss_bytes"])
            self.assertFalse(report["arms"]["candidate"]["coverage"]["completed"])
            self.assertIsNone(report["arms"]["candidate"]["quiet_reload_delta"])
            (directory / 'coverage.json').unlink()
            incomplete = HARNESS.summarize(root)
            self.assertFalse(incomplete['arms']['baseline']['coverage']['completed'])
            self.assertEqual(incomplete['arms']['baseline']['quiet_reload_delta'], 0)

    def test_no_probe_profile_summarizes_all_completed_unchanged_cycles(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            config = configuration(probe_interval=0, arms=[{"name": "baseline", "image": "base"}])
            HARNESS.write_json(root / "run.json", config)
            d = root / "baseline"
            d.mkdir()
            for stamp, cpu, allocated in ((0, 0, 0), (5, 1, 10), (10, 3, 40)):
                HARNESS.append_json(d / "samples.jsonl", {"epoch": stamp, "phase": "quiet", "metrics": {
                    "process_cpu_seconds_total": cpu, "go_memstats_alloc_bytes_total": allocated}})
            HARNESS.write_json(d / "coverage.json", {"completed": True, "quiet_end_epoch": 5, "route_resyncs": []})
            result = HARNESS.summarize(root)["arms"]["baseline"]
            self.assertEqual(result["quiet_allocation_bytes"], 40)

    def test_summary_keeps_probe_timeouts_separate_from_observed_latency(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            config = configuration(arms=[{"name": "baseline", "image": "base"}])
            HARNESS.write_json(root / "run.json", config)
            (root / "baseline").mkdir()
            HARNESS.append_json(root / "baseline/probes.jsonl", {"status_seconds": None,
                "route_config_seconds": 2, "endpoint_config_seconds": 4, "failed_stages": ["status_seconds"], "timeout_seconds": 120})
            report = HARNESS.summarize(root)["arms"]["baseline"]
            self.assertEqual(report["failed_probe_count"], 1)
            self.assertIsNone(report["max_probe_seconds"]["status_seconds"])
            self.assertEqual(report["max_probe_seconds"]["route_config_seconds"], 2)


class ServerObservationTests(unittest.TestCase):
    """Require direct in-cluster observations without exec or port forwarding."""

    def client(self):
        oc = mock.Mock()
        oc.observer_endpoints = {"pod": {"pod_ip": "10.0.0.9", "observer_url": "http://10.0.0.9:8181"}}
        return oc

    def test_direct_route_checks_issue_no_exec(self):
        oc = self.client()
        oc.get.return_value = {"status": {"ingress": [{"routerName": "resync-test",
            "host": "probe-1.test.example.test", "conditions": [{"type": "Admitted", "status": "True"}]}]}}
        with mock.patch.object(HARNESS, "observer_get", return_value={"present": True}) as observe, \
                mock.patch.object(HARNESS, "wait_until", side_effect=lambda p, *a: self.assertTrue(p())):
            result = HARNESS.probe(oc, {"namespace": "test"}, "pod", 1, 30)
        self.assertFalse(result["failed_stages"])
        self.assertEqual([c.kwargs["kind"] for c in observe.call_args_list], ["host", "endpoint"])
        self.assertTrue(all(c.args[0] == "patch" for c in oc.run.call_args_list))
        oc.spawn.assert_not_called()

    def test_direct_certificate_checks_issue_no_exec_or_forward(self):
        oc = self.client()
        context = mock.MagicMock()
        context.wrap_socket.return_value.__enter__.return_value.getpeercert.return_value = b"cert"
        with tempfile.TemporaryDirectory() as temporary, \
                mock.patch.object(HARNESS, "observer_get", return_value={"present": True}), \
                mock.patch.object(HARNESS.ssl, "SSLContext", return_value=context), \
                mock.patch.object(HARNESS.ssl, "PEM_cert_to_DER_cert", return_value=b"cert"), \
                mock.patch.object(HARNESS.socket, "create_connection", return_value=mock.MagicMock()) as connection:
            result = HARNESS.certificate_probe(oc, {"namespace": "test"}, "pod", "header\nsignature\nfooter", "key", 1, Path(temporary))
        self.assertFalse(result["failed_stages"])
        connection.assert_called_once_with(("10.0.0.9", 8443), timeout=2)
        self.assertEqual(context.wrap_socket.call_args.kwargs["server_hostname"], "r-000000.test.example.test")
        self.assertEqual(oc.run.call_count, 1)
        oc.spawn.assert_not_called()

    def test_direct_cgroup_preserves_unavailable_accounting(self):
        oc = self.client()
        with tempfile.TemporaryDirectory() as temporary, \
                mock.patch.object(HARNESS, "observer_get", return_value={"cpu_stat": None, "observer_cpu_seconds": 0.2}):
            path = Path(temporary) / "cgroup.json"
            HARNESS.snapshot_cgroup(oc, "pod", path)
            self.assertIsNone(json.loads(path.read_text())["cpu_stat"])
            self.assertEqual(json.loads(path.read_text())["observer_cpu_seconds"], 0.2)
        oc.run.assert_not_called()

    def test_local_process_cannot_claim_server_execution(self):
        with mock.patch.dict(HARNESS.os.environ, {}, clear=True):
            with self.assertRaisesRegex(RuntimeError, "inside its Kubernetes Job"):
                HARNESS.register_observer(self.client(), "pod", {"status": {"podIP": "10.0.0.9"}})

    def test_server_client_prohibits_fallback_to_exec_and_forwarding(self):
        with mock.patch.dict(HARNESS.os.environ, {"RESYNC_REQUIRE_DIRECT": "1"}), \
                mock.patch.object(HARNESS.subprocess, "run") as run, \
                mock.patch.object(HARNESS.subprocess, "Popen") as spawn:
            client = HARNESS.OC("admin")
            for command in ("exec", "port-forward"):
                with self.assertRaisesRegex(RuntimeError, "prohibit"):
                    client.run(command, "pod")
                with self.assertRaisesRegex(RuntimeError, "prohibit"):
                    client.spawn([command, "pod"], None, None)
            run.assert_not_called()
            spawn.assert_not_called()


class QuietReuseTests(unittest.TestCase):
    """Reuse only the completed phase of an interrupted observation."""

    def quiet_source(self, source, markers=True):
        source.mkdir()
        HARNESS.write_json(source / "pod-start.json", {"metadata": {"uid": "original-pod"}})
        HARNESS.write_json(source / "observation.json", {"started_epoch": 1000})
        for stamp, phase in ((1001, "quiet"), (1003, "quiet"), (1004, "quiet"), (1005, "quiet"), (1006, "probes")):
            HARNESS.append_json(source / "samples.jsonl", {"epoch": stamp, "phase": phase, "metrics": {}})
        log = '1970-01-01T00:16:40Z "Starting reflector" type="*v1.Route" reflector="route.go:1"\n'
        if markers:
            log += '1970-01-01T00:16:44Z "Forcing resync" reflector="route.go:1"\n'
            log += '1970-01-01T00:16:48Z "Forcing resync" reflector="route.go:1"\n'
        (source / "router.log").write_text(log)
        routes = {"items": [{"status": {"ingress": [{"routerName": "resync-test",
                    "conditions": [{"type": "Admitted", "status": "True"}]}]}}]}
        for name in ("routes-before.json", "routes-quiet-end.json"):
            HARNESS.write_json(source / name, routes)
        for name in ("cgroup-before.json", "cgroup-quiet-end.json"):
            HARNESS.write_json(source / name, {"cpu_stat": None})

    def test_reuse_preserves_source_and_excludes_interrupted_probe_phase(self):
        with tempfile.TemporaryDirectory() as temporary:
            source, destination = Path(temporary) / "old", Path(temporary) / "new"
            self.quiet_source(source)
            destination.mkdir()
            config = configuration(count=1, sample_seconds=1, tail_seconds=1)
            reused = HARNESS.reuse_completed_quiet(source, destination, config)
            self.assertEqual(reused["pod_uid"], "original-pod")
            self.assertEqual(reused["quiet_end_epoch"], 1005)
            self.assertEqual([e["epoch"] for e in reused["route_resyncs"]], [1004])
            self.assertEqual(len(HARNESS.json_lines(destination / "samples.jsonl")), 4)
            self.assertEqual(len(HARNESS.json_lines(source / "samples.jsonl")), 5)

    def test_reuse_rejects_elapsed_time_without_observed_group(self):
        with tempfile.TemporaryDirectory() as temporary:
            source, destination = Path(temporary) / "old", Path(temporary) / "new"
            self.quiet_source(source, markers=False)
            destination.mkdir()
            with self.assertRaisesRegex(RuntimeError, "no complete observed group"):
                HARNESS.reuse_completed_quiet(source, destination, configuration(count=1, tail_seconds=1))

    def test_reuse_rejects_missing_metrics_around_group(self):
        with tempfile.TemporaryDirectory() as temporary:
            source, destination = Path(temporary) / "old", Path(temporary) / "new"
            self.quiet_source(source)
            destination.mkdir()
            samples = [{"epoch": 900, "phase": "quiet"}, {"epoch": 1100, "phase": "quiet"}]
            (source / "samples.jsonl").write_text(''.join(json.dumps(s) + '\n' for s in samples))
            with self.assertRaisesRegex(RuntimeError, "metrics do not bracket"):
                HARNESS.reuse_completed_quiet(source, destination, configuration(count=1, tail_seconds=1))


class SafetyTests(unittest.TestCase):
    """Check context binding, deletion ownership, and failure propagation."""

    def test_oc_passes_arguments_without_a_shell_and_propagates_failures(self):
        with mock.patch.object(HARNESS.subprocess, "run") as run:
            run.return_value = subprocess.CompletedProcess([], 0, "{}", "")
            HARNESS.OC("test-context").run("get", "namespace", "literal;$(hostname)")
            self.assertEqual(run.call_args.args[0], ["oc", "--context", "test-context", "--request-timeout=30s",
                                                    "get", "namespace", "literal;$(hostname)"])
            self.assertNotIn("shell", run.call_args.kwargs)
            run.return_value = subprocess.CompletedProcess([], 1, "", "forbidden")
            with self.assertRaisesRegex(RuntimeError, "forbidden"):
                HARNESS.OC("test-context").get("pods")

    def test_streams_have_no_short_request_deadline(self):
        with mock.patch.object(HARNESS.subprocess, "Popen") as popen:
            HARNESS.OC("test").spawn(["logs", "--follow"], mock.Mock(), mock.Mock())
            self.assertIn("--request-timeout=0", popen.call_args.args[0])
            self.assertNotIn("--request-timeout=30s", popen.call_args.args[0])

    def test_external_field_pruning_is_not_accepted_as_an_external_workload(self):
        oc = mock.Mock()
        oc.run.return_value = json.dumps({"spec": {"tls": {"termination": "edge"}}})
        with self.assertRaisesRegex(RuntimeError, "did not preserve"):
            HARNESS.check_external_field(oc, {"namespace": "test"}, configuration())
        oc.run.return_value = json.dumps({"spec": {"tls": {"externalCertificate": {"name": "r-000000"}}}})
        HARNESS.check_external_field(oc, {"namespace": "test"}, configuration())

    def test_stop_kills_and_reaps_an_unresponsive_child(self):
        process = mock.Mock()
        process.poll.return_value = None
        process.wait.side_effect = [subprocess.TimeoutExpired("oc", 5), 0]
        HARNESS.stop(process)
        process.terminate.assert_called_once()
        process.kill.assert_called_once()
        self.assertEqual(process.wait.call_count, 2)

    def test_cleanup_rejects_wrong_cluster_before_deleting(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            HARNESS.write_json(root / "run.json", {"server": "https://original", "arms": []})
            with mock.patch.object(HARNESS, "OC") as oc:
                oc.return_value.server.return_value = "https://different"
                with self.assertRaisesRegex(RuntimeError, "does not match"):
                    HARNESS.cleanup(argparse.Namespace(context="test", results_dir=str(root)))
                oc.return_value.run.assert_not_called()

    def test_cleanup_rejects_unowned_resource(self):
        oc = mock.Mock()
        oc.run.return_value = json.dumps({"metadata": {"name": "test", "labels": {HARNESS.LABEL: "different-run"}}})
        with self.assertRaisesRegex(RuntimeError, "not owned"):
            HARNESS.cleanup_arm(oc, {"deployment": "test", "namespace": "test"}, configuration())
        self.assertEqual(oc.run.call_count, 1)

    def test_resume_rejects_wrong_cluster_without_executing(self):
        with tempfile.TemporaryDirectory() as temporary:
            source = Path(temporary) / "source"
            source.mkdir()
            HARNESS.write_json(source / "run.json", {"server": "https://old", "arms": []})
            with mock.patch.object(HARNESS, "OC") as oc, mock.patch.object(HARNESS, "execute_run") as execute:
                oc.return_value.server.return_value = "https://other"
                with self.assertRaisesRegex(RuntimeError, "does not match"):
                    HARNESS.resume(argparse.Namespace(context="test", from_results=str(source), results_dir=str(Path(temporary) / "new")))
                execute.assert_not_called()

    def test_resume_keeps_original_results_and_pod_identity(self):
        with tempfile.TemporaryDirectory() as temporary:
            source, destination = Path(temporary) / "old", Path(temporary) / "new"
            (source / "baseline").mkdir(parents=True)
            (source / "candidate").mkdir()
            config = configuration(server="https://same", arms=[{"name": "baseline"}, {"name": "candidate"}])
            HARNESS.write_json(source / "run.json", config)
            HARNESS.write_json(source / "baseline" / "pod-start.json", {"metadata": {"uid": "original-pod"}})
            (source / "baseline" / "samples.jsonl").write_text('{"old": true}\n')
            with mock.patch.object(HARNESS, "OC") as oc, mock.patch.object(HARNESS, "execute_run") as execute:
                oc.return_value.server.return_value = "https://same"
                HARNESS.resume(argparse.Namespace(context="test", from_results=str(source), results_dir=str(destination)))
            new_config = json.loads((destination / "run.json").read_text())
            self.assertEqual(new_config["resume_existing_pods"], {"baseline": "original-pod"})
            self.assertEqual(new_config["resumed_from"], str(source.resolve()))
            self.assertFalse((destination / "baseline" / "samples.jsonl").exists())
            self.assertEqual((source / "baseline" / "samples.jsonl").read_text(), '{"old": true}\n')
            execute.assert_called_once()


class StreamTests(unittest.TestCase):
    """Exercise normal watch termination and bounded reconnection."""

    def test_clean_watch_eof_is_reconnected_and_gap_is_recorded(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            oc = mock.Mock()
            processes = [mock.Mock(), mock.Mock(), mock.Mock()]
            for process in processes:
                process.poll.return_value = None
            processes[1].poll.return_value = 0
            commands = [["logs"], ["get", "routes", "--watch-only"], ["port-forward", ":1936"]]
            streams = [io.StringIO() for _ in range(6)]
            HARNESS.reconnect_streams(oc, processes, commands, streams, directory, "12345", [[], [], []])
            oc.spawn.assert_called_once_with(commands[1], streams[2], streams[3])
            record = HARNESS.json_lines(directory / "stream-restarts.jsonl")[0]
            self.assertEqual(record["stream"], "Route watch")
            self.assertTrue(record["event_gap_possible"])

    def test_log_reconnect_uses_last_timestamp(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            (directory / "router.log").write_text('2026-11-10T15:11:34.123456789Z a log line\n')
            oc = mock.Mock()
            processes = [mock.Mock()]
            processes[0].poll.return_value = 0
            streams = [io.StringIO(), io.StringIO()]
            HARNESS.reconnect_streams(oc, processes, [["logs", "--follow"]], streams, directory, "12345", [[]])
            self.assertIn("--since-time=2026-11-10T15:11:34.123456789Z", oc.spawn.call_args.args[0])

    def test_repeated_stream_failure_is_bounded(self):
        with tempfile.TemporaryDirectory() as temporary:
            processes = [mock.Mock()]
            processes[0].poll.return_value = 1
            with mock.patch.object(HARNESS.time, "time", return_value=100):
                with self.assertRaisesRegex(RuntimeError, "repeatedly stopped"):
                    HARNESS.reconnect_streams(mock.Mock(), processes, [["logs"]], [], Path(temporary), "12345", [[90, 91, 92]])

    def test_port_forward_rebinds_the_original_local_port(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            path = directory / "port-forward.log"
            processes = [mock.Mock(), mock.Mock(), mock.Mock()]
            for process in processes:
                process.poll.return_value = None
            processes[2].poll.return_value = 1
            oc = mock.Mock()
            def spawn(command, output, errors):
                output.write('Forwarding from 127.0.0.1:12345 -> 1936\n')
                output.flush()
                return mock.Mock()
            oc.spawn.side_effect = spawn
            with path.open('w') as output:
                streams = [io.StringIO() for _ in range(4)] + [output, io.StringIO()]
                HARNESS.reconnect_streams(oc, processes, [['logs'], ['get'], ['port-forward', ':1936']], streams, directory, '12345', [[], [], []])
            self.assertEqual(oc.spawn.call_args.args[0][-1], '12345:1936')

    def test_port_forward_startup_failures_retry_and_remain_bounded(self):
        for outcomes in (("exit", "listen"), ("hang", "listen"), ("exit", "exit", "exit")):
            with self.subTest(outcomes=outcomes), tempfile.TemporaryDirectory() as temporary:
                directory = Path(temporary)
                processes = [mock.Mock(), mock.Mock(), mock.Mock()]
                for process in processes:
                    process.poll.return_value = None
                processes[2].poll.return_value = 1
                oc, spawned = mock.Mock(), []
                def spawn(command, output, errors):
                    outcome = outcomes[len(spawned)]
                    process = mock.Mock()
                    process.poll.return_value = 1 if outcome == "exit" else None
                    spawned.append((process, outcome))
                    if outcome == "listen":
                        output.write('Forwarding from 127.0.0.1:12345 -> 1936\n')
                        output.flush()
                    return process
                oc.spawn.side_effect = spawn
                def wait(predicate, *args):
                    if not predicate():
                        raise HARNESS.ObservationTimeout("startup hung")
                with (directory / "port-forward.log").open('w') as output, \
                     mock.patch.object(HARNESS.time, "time", return_value=100), \
                     mock.patch.object(HARNESS.time, "sleep"), \
                     mock.patch.object(HARNESS, "wait_until", side_effect=wait):
                    # A previous process's listening line must not mask a failed startup.
                    output.write('Forwarding from 127.0.0.1:12345 -> 1936\n')
                    output.flush()
                    streams = [io.StringIO() for _ in range(4)] + [output, io.StringIO()]
                    args = (oc, processes, [['logs'], ['get'], ['port-forward', ':1936']], streams, directory, '12345', [[], [], []])
                    if outcomes[-1] == "exit":
                        with self.assertRaisesRegex(RuntimeError, "repeatedly stopped"):
                            HARNESS.reconnect_streams(*args)
                    else:
                        HARNESS.reconnect_streams(*args)
                self.assertEqual(oc.spawn.call_count, len(outcomes))
                self.assertEqual(len(HARNESS.json_lines(directory / "stream-startup-failures.jsonl")),
                                 sum(outcome != "listen" for outcome in outcomes))
                for process, outcome in spawned:
                    if outcome == "hang":
                        process.terminate.assert_called_once()
                self.assertTrue(all(call.args[0][-1] == '12345:1936' for call in oc.spawn.call_args_list))

    def test_startup_failure_recovers_owned_original_pod_without_readiness_claim(self):
        with tempfile.TemporaryDirectory() as temporary:
            previous = Path(temporary)
            pod = {"metadata": {"name": "test", "uid": "original", "labels": {HARNESS.LABEL: "rr-unit"}},
                   "status": {"conditions": [{"type": "Ready", "status": "False"}],
                              "containerStatuses": [{"restartCount": 0}]}}
            HARNESS.write_json(previous / "pods-failure.json", {"items": [pod]})
            recovered, startup = HARNESS.original_pod_evidence(previous, configuration())
            self.assertTrue(startup)
            self.assertEqual(recovered["metadata"]["uid"], "original")
            self.assertEqual(recovered["status"]["conditions"][0]["status"], "False")
            for changed in (dict(pod, metadata={"name": "test", "labels": {HARNESS.LABEL: "another-run"}}),
                            dict(pod, status={"containerStatuses": [{"restartCount": 1}]})):
                HARNESS.write_json(previous / "pods-failure.json", {"items": [changed]})
                with self.assertRaises(RuntimeError):
                    HARNESS.original_pod_evidence(previous, configuration())

    def test_resume_waits_for_same_starting_pod_and_never_redeploys(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            config = configuration(resume_existing_pods={"baseline": "original"}, resume_startup_pods=["baseline"])
            arm = dict(name="baseline", deployment="test")
            first = {"metadata": {"name": "pod", "uid": "original"},
                     "status": {"containerStatuses": [{"restartCount": 0}], "conditions": []}}
            replacement = dict(first, metadata={"name": "pod", "uid": "changed"})
            with mock.patch.object(HARNESS, "pod", side_effect=[first, replacement]):
                oc = mock.Mock()
                with self.assertRaisesRegex(RuntimeError, "replaced or restarted"):
                    HARNESS.measure(oc, arm, config, directory)
            oc.apply.assert_not_called()

    def test_resume_refuses_a_replaced_pod_before_redeployment(self):
        with tempfile.TemporaryDirectory() as temporary:
            oc = mock.Mock()
            oc.get.return_value = {'items': [{'metadata': {'uid': 'replacement', 'name': 'pod'}}]}
            config = configuration(resume_existing_pods={'baseline': 'original'})
            with self.assertRaisesRegex(RuntimeError, 'pod UID changed'):
                HARNESS.measure(oc, {'name': 'baseline', 'deployment': 'test'}, config, Path(temporary))
            oc.apply.assert_not_called()


class MeasurementTests(unittest.TestCase):
    """Exercise the observation loop without a cluster or real waiting."""

    def measurement(self, directory, emit_markers, probe_delay=0, probe_failure=False, reused_quiet=False, metric_timeouts=0,
                    scheduled=False, tail_seconds=1, continuous_markers=False):
        config = configuration(count=1, settle_seconds=1, sample_seconds=1, tail_seconds=tail_seconds,
                               resync_seconds=4, probe_interval=1, probe_at_resync=scheduled)
        arm = dict(name="baseline", namespace="test", deployment="test", image="base")
        HARNESS.write_json(directory / "router.json", {"items": []})
        router_pod = {"metadata": {"uid": "pod-uid", "name": "test-pod"},
                      "spec": {"nodeName": "worker"},
                      "status": {"containerStatuses": [{"restartCount": 0, "imageID": "sha256:base",
                                  "state": {"running": {"startedAt": "1970-01-01T00:16:40Z"}}}],
                                 "conditions": [{"type": "Ready", "lastTransitionTime": "1970-01-01T00:16:40Z"}]}}
        route = {"metadata": {"name": "bulk", "resourceVersion": "1"},
                 "status": {"ingress": [{"routerName": "resync-test",
                                          "conditions": [{"type": "Admitted", "status": "True"}]}]}}
        if reused_quiet:
            config.update(resume_existing_pods={"baseline": "pod-uid"}, reused_quiet_windows={"baseline": {
                "pod_uid": "pod-uid", "started_epoch": 900, "quiet_end_epoch": 905,
                "route_resyncs": [{"epoch": 904}], "source_results": "old/baseline"}})
            for stamp in (901, 905):
                HARNESS.append_json(directory / "samples.jsonl", {"epoch": stamp, "phase": "quiet",
                                    "metrics": {"process_cpu_seconds_total": 0, "template_router_reload_seconds_count": 1}})
            HARNESS.write_json(directory / "routes-before.json", {"items": [route]})
            HARNESS.write_json(directory / "routes-quiet-end.json", {"items": [route]})
        oc = mock.Mock()
        oc.run.return_value = "usage_usec 100\nnr_throttled 0\nthrottled_usec 0\n"
        oc.get.side_effect = lambda kind, *args: {"items": [router_pod] if kind == "pods" else [route]}
        clock = [1000]
        children = []

        def sleep(seconds):
            clock[0] += seconds
            path = directory / "router.log"
            if path.exists() and emit_markers:
                lines = ['1970-01-01T00:16:40Z "Starting reflector" type="*v1.Route" reflector="route.go:1"']
                if reused_quiet:
                    lines.append('1970-01-01T00:16:00Z "Forcing resync" reflector="route.go:1"')
                stamps = range(1004, 1045, 4) if continuous_markers else (1004, 1008)
                for stamp in stamps:
                    iso = HARNESS.datetime.datetime.fromtimestamp(stamp, HARNESS.datetime.timezone.utc).isoformat()
                    if clock[0] >= stamp:
                        lines.append(f'{iso} "Forcing resync" reflector="route.go:1"')
                path.write_text("\n".join(lines))

        def spawn(args, output, errors):
            if args[0] == "port-forward":
                output.write("Forwarding from 127.0.0.1:12345 -> 1936\n")
                output.flush()
            process = mock.Mock()
            process.poll.return_value = None
            children.append((process, output, errors))
            return process

        oc.spawn.side_effect = spawn
        response = mock.MagicMock()
        response.__enter__.return_value.read.side_effect = lambda: (
            f"process_cpu_seconds_total {clock[0] - 1000}\n"
            "template_router_reload_seconds_count 1\n").encode()
        remaining_timeouts = [metric_timeouts]
        def open_metrics(*args, **kwargs):
            if remaining_timeouts[0]:
                remaining_timeouts[0] -= 1
                sleep(1)
                raise TimeoutError("timed out")
            return response
        probe = mock.Mock(side_effect=lambda *args: {"status_seconds": 0.1, "route_config_seconds": 0.2,
                                                    "endpoint_config_seconds": 0.3, "started_epoch": clock[0],
                                                    "failed_stages": ["status_seconds"] if probe_failure else []})
        executor = mock.Mock()
        def submit(function, *args):
            submitted = clock[0]
            future = mock.Mock()
            finished = max(submitted, args[5]) + probe_delay if scheduled else submitted + probe_delay
            future.done.side_effect = lambda: clock[0] >= finished
            future.result.side_effect = lambda: probe(*args[:5]) if scheduled else function(*args)
            return future
        executor.submit.side_effect = submit
        with mock.patch.object(HARNESS.time, "time", side_effect=lambda: clock[0]), \
             mock.patch.object(HARNESS.time, "monotonic", side_effect=lambda: clock[0]), \
             mock.patch.object(HARNESS.time, "sleep", side_effect=sleep), \
             mock.patch.object(HARNESS.urllib.request, "urlopen", side_effect=open_metrics), \
             mock.patch.object(HARNESS, "probe", probe), \
             mock.patch.object(HARNESS, "ThreadPoolExecutor", return_value=executor), \
             mock.patch("sys.stdout", new_callable=io.StringIO):
            if emit_markers:
                HARNESS.measure(oc, arm, config, directory)
            else:
                with self.assertRaisesRegex(RuntimeError, "only 0 Route resyncs observed"):
                    HARNESS.measure(oc, arm, config, directory)
        for child, output, errors in children:
            child.terminate.assert_called_once()
            child.wait.assert_called_once()
            self.assertTrue(output.closed)
            self.assertTrue(errors.closed)
        return probe

    def test_two_observed_cycles_separate_quiet_and_probe_windows(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            probe = self.measurement(directory, True)
            coverage = json.loads((directory / "coverage.json").read_text())
            self.assertTrue(coverage["completed"])
            self.assertEqual(len(coverage["route_resyncs"]), 2)
            self.assertEqual(coverage["quiet_end_epoch"], 1005)
            phases = {s["phase"] for s in HARNESS.json_lines(directory / "samples.jsonl")}
            self.assertEqual(phases, {"quiet", "probes"})
            self.assertGreater(probe.call_count, 0)
            self.assertTrue((directory / "routes-quiet-end.json").exists())

    def test_fast_scheduled_probe_does_not_schedule_another_during_final_tail(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            probe = self.measurement(directory, True, scheduled=True, tail_seconds=2, continuous_markers=True)
            self.assertEqual(len(json.loads((directory / "coverage.json").read_text())["route_resyncs"]), 2)
            self.assertEqual(HARNESS.json_lines(directory / "samples.jsonl")[-1]["epoch"], 1010)
            probe.assert_called_once()

    def test_pending_probe_does_not_move_tail_to_later_unneeded_groups(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            probe = self.measurement(directory, True, scheduled=True, tail_seconds=2, probe_delay=9, continuous_markers=True)
            self.assertEqual(HARNESS.json_lines(directory / "samples.jsonl")[-1]["epoch"], 1017)
            probe.assert_called_once()

    def test_elapsed_time_without_markers_cannot_complete_coverage(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            probe = self.measurement(directory, False)
            self.assertFalse((directory / "coverage.json").exists())
            probe.assert_not_called()

    def test_pending_probe_does_not_block_metrics_or_resync_observation(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            probe = self.measurement(directory, True, probe_delay=10)
            samples = HARNESS.json_lines(directory / "samples.jsonl")
            self.assertGreaterEqual(len([s for s in samples if 1006 <= s["epoch"] < 1016]), 10)
            self.assertTrue(json.loads((directory / "coverage.json").read_text())["completed"])
            probe.assert_called_once()

    def test_recorded_probe_failure_does_not_abort_coverage(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            self.measurement(directory, True, probe_failure=True)
            self.assertTrue(json.loads((directory / "coverage.json").read_text())["completed"])
            self.assertTrue(HARNESS.json_lines(directory / "probes.jsonl")[0]["failed_stages"])

    def test_quiet_reuse_needs_one_new_group_and_excludes_unobserved_groups(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            self.measurement(directory, True, reused_quiet=True)
            coverage = json.loads((directory / "coverage.json").read_text())
            self.assertEqual([e["epoch"] for e in coverage["route_resyncs"]], [904, 1004])
            self.assertEqual(coverage["quiet_end_epoch"], 905)
            self.assertEqual(len([s for s in HARNESS.json_lines(directory / "samples.jsonl") if s["phase"] == "quiet"]), 2)
            self.assertTrue((directory / "routes-resume.json").exists())
            self.assertIn("reused completed quiet window", (directory / "metric-gaps.jsonl").read_text())

    def test_brief_metrics_timeouts_are_recorded_without_aborting(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            self.measurement(directory, True, metric_timeouts=2)
            self.assertEqual(len(HARNESS.json_lines(directory / "metric-gaps.jsonl")), 2)
            self.assertTrue(json.loads((directory / "coverage.json").read_text())["completed"])

    def test_continuous_missing_metrics_cannot_bypass_deadline(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            with self.assertRaisesRegex(RuntimeError, "only 0 Route resyncs observed"):
                self.measurement(directory, True, metric_timeouts=1000)
            self.assertFalse((directory / "coverage.json").exists())

    def test_group_without_bracketing_metrics_cannot_complete_coverage(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            with self.assertRaisesRegex(RuntimeError, "only 1 Route resyncs observed"):
                self.measurement(directory, True, metric_timeouts=6)
            self.assertFalse((directory / "coverage.json").exists())
            gaps = HARNESS.json_lines(directory / "resync-observation-gaps.jsonl")
            self.assertEqual([g["event"]["epoch"] for g in gaps], [1004])


if __name__ == "__main__":
    unittest.main()
