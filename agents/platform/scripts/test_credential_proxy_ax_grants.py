#!/usr/bin/env python3
"""Unit tests for AX active task grants and protected log namespaces."""

from __future__ import annotations

import json
import os
import socketserver
import sys
import tempfile
import threading
import unittest
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from unittest import mock

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import credential_proxy  # noqa: E402
import task_confinement  # noqa: E402
from credential_proxy import (  # noqa: E402
    AX_GRANTS_ENFORCE_ENV,
    AX_GRANTS_SOCKET_ENV,
    AXActiveGrantGate,
    AXGrantRefused,
    CALLER_ROLE_SHELL,
    CredentialProxyHandler,
    EXTRA_PROTECTED_LOG_NAMESPACES_ENV,
    PLATFORM_NAMESPACE_ENV,
    Policy,
    Principal,
    RULE_AX_GRANT,
)
from test_credential_proxy_profile import _RecordingExecutor, _StubAuthenticator  # noqa: E402

OIDC_WORKLOAD = "actor/default/platform-agent-s-abc"
OIDC_UID = "actor-uid-12345"
PROFILE_WORKLOAD = "system:serviceaccount:kubeagents-profiles:agentprofile-chat-read"


class _AXGrantHandler(BaseHTTPRequestHandler):
    """Serve fake GET /ax-grant responses on a Unix socket."""

    def do_GET(self) -> None:  # noqa: N802 - http.server method name
        server = self.server
        server.requests.append(self.path)
        status, body = server.answer
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, format, *args) -> None:  # noqa: A002 - http.server method name
        pass

    def address_string(self) -> str:
        return "unix"


class FakeAXGrantsServer(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    """Local Unix-socket HTTP server for AX active grant tests."""

    daemon_threads = True

    def __init__(self, path: str) -> None:
        super().__init__(path, _AXGrantHandler)
        self.requests: list[str] = []
        self.answer: tuple[int, bytes] = (
            200,
            json.dumps(
                {
                    "ok": True,
                    "grant": {
                        "actor_uid": OIDC_UID,
                        "task_name": "task-1",
                        "session_id": "sess-1",
                        "atespace": "default",
                        "target_cluster": "gke_proj-a_us-central1_cluster-a",
                        "namespace": "default",
                        "profile": "chat",
                        "expires_at": "2026-12-05T00:00:00Z",
                    },
                }
            ).encode("utf-8"),
        )

    @classmethod
    def start(cls, test: unittest.TestCase) -> FakeAXGrantsServer:
        directory = tempfile.mkdtemp()
        path = os.path.join(directory, "ax-grants.sock")
        server = cls(path)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        test.addCleanup(os.rmdir, directory)
        test.addCleanup(lambda: os.path.exists(path) and os.unlink(path))
        test.addCleanup(server.server_close)
        test.addCleanup(server.shutdown)
        return server


class _BrokerHarness:
    """Start a local CredentialProxyHandler server for one test."""

    def __init__(
        self,
        test: unittest.TestCase,
        principal: Principal,
        ax_grant_gate: AXActiveGrantGate | None = None,
    ) -> None:
        self.executor = _RecordingExecutor()
        handler_cls = type(
            "TestAXHandler",
            (CredentialProxyHandler,),
            {
                "authenticator": _StubAuthenticator(principal),
                "executor": self.executor,
                "policy": Policy(rules=[], blocked_message="blocked"),
                "max_request_bytes": 1 << 20,
                "enforce_read_only": True,
                "ax_grant_gate": ax_grant_gate,
                "profile_gate": None,
                "session_gate": None,
            },
        )
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), handler_cls)
        self.port = self.server.server_address[1]
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        test.addCleanup(self.server.server_close)
        test.addCleanup(self.server.shutdown)

    def post_exec(
        self,
        argv: list[str],
        *,
        kubeconfig_context: str | None = None,
    ) -> tuple[int, dict]:
        payload: dict = {"argv": argv}
        if kubeconfig_context is not None:
            payload["kubeconfigContext"] = kubeconfig_context
        req = urllib.request.Request(
            f"http://127.0.0.1:{self.port}/v1/exec",
            data=json.dumps(payload).encode("utf-8"),
            headers={
                "Content-Type": "application/json",
                "Authorization": "Bearer stub-token",
            },
            method="POST",
        )
        try:
            with urllib.request.urlopen(req, timeout=5) as resp:
                return resp.status, json.loads(resp.read().decode("utf-8"))
        except urllib.error.HTTPError as exc:
            return exc.code, json.loads(exc.read().decode("utf-8"))


class WithheldLogNamespacesTest(unittest.TestCase):
    """Test protected control-plane log namespace calculation."""

    def test_oidc_actor_includes_platform_and_extra_namespaces(self) -> None:
        env = {
            PLATFORM_NAMESPACE_ENV: "kubeagents-system",
            EXTRA_PROTECTED_LOG_NAMESPACES_ENV: "ax-system,ate-system",
        }
        got = credential_proxy.withheld_log_namespaces(OIDC_WORKLOAD, env)
        self.assertEqual(got, frozenset({"kubeagents-system", "ax-system", "ate-system"}))

    def test_oidc_actor_fails_closed_without_platform_namespace(self) -> None:
        env = {
            EXTRA_PROTECTED_LOG_NAMESPACES_ENV: "ax-system,ate-system",
        }
        got = credential_proxy.withheld_log_namespaces(OIDC_WORKLOAD, env)
        self.assertIsNone(got)

    def test_profile_serviceaccount_includes_extra_namespaces(self) -> None:
        env = {
            PLATFORM_NAMESPACE_ENV: "kubeagents-system",
            EXTRA_PROTECTED_LOG_NAMESPACES_ENV: "ax-system, ate-system, INVALID_NS, ",
        }
        got = credential_proxy.withheld_log_namespaces(PROFILE_WORKLOAD, env)
        self.assertEqual(
            got,
            frozenset({"kubeagents-profiles", "kubeagents-system", "ax-system", "ate-system"}),
        )

    def test_unknown_workload_returns_none(self) -> None:
        env = {
            PLATFORM_NAMESPACE_ENV: "kubeagents-system",
            EXTRA_PROTECTED_LOG_NAMESPACES_ENV: "ax-system,ate-system",
        }
        self.assertIsNone(credential_proxy.withheld_log_namespaces("unauthenticated", env))


class OIDCLogEnforcementTest(unittest.TestCase):
    """Test OIDC caller log read blocking and filtering."""

    def setUp(self) -> None:
        self.principal = Principal(
            workload=OIDC_WORKLOAD,
            uid=OIDC_UID,
            role=CALLER_ROLE_SHELL,
            auth_source="oidc",
        )
        self.env = {
            PLATFORM_NAMESPACE_ENV: "kubeagents-system",
            EXTRA_PROTECTED_LOG_NAMESPACES_ENV: "ax-system,ate-system",
        }

    def test_oidc_kubectl_logs_blocked_for_protected_namespaces(self) -> None:
        for ns in ("kubeagents-system", "ax-system", "ate-system"):
            with self.subTest(namespace=ns):
                with self.assertRaises(task_confinement.ConfinementRefusal) as ctx:
                    credential_proxy.withhold_own_logs(
                        ["kubectl", "logs", "-n", ns, "pod-a"],
                        OIDC_WORKLOAD,
                        self.env,
                    )
                self.assertEqual(ctx.exception.rule, task_confinement.RULE_PROFILE_LOG_READ)
        with self.assertRaises(task_confinement.ConfinementRefusal) as ctx:
            credential_proxy.withhold_own_logs(
                ["kubectl", "logs", "--all-namespaces", "pod-a"],
                OIDC_WORKLOAD,
                self.env,
            )
        self.assertEqual(ctx.exception.rule, task_confinement.RULE_PROFILE_LOG_READ)

    def test_oidc_kubectl_logs_allowed_for_default_and_chat(self) -> None:
        for argv in (
            ["kubectl", "logs", "pod-a"],
            ["kubectl", "logs", "-n", "default", "pod-a"],
            ["kubectl", "logs", "-n", "chat", "pod-a"],
        ):
            with self.subTest(argv=argv):
                got = credential_proxy.withhold_own_logs(argv, OIDC_WORKLOAD, self.env)
                self.assertEqual(got, argv)

    def test_oidc_gcloud_logging_read_excludes_protected_namespaces(self) -> None:
        harness = _BrokerHarness(self, self.principal)
        with mock.patch.dict(os.environ, self.env, clear=False):
            status, _ = harness.post_exec(["gcloud", "logging", "read", "severity>=ERROR"])
            self.assertEqual(status, 200)
        self.assertEqual(len(harness.executor.calls), 1)
        recorded_argv = harness.executor.calls[0][0]
        joined = " ".join(recorded_argv)
        for ns in ("kubeagents-system", "ax-system", "ate-system"):
            self.assertIn(ns, joined)

    def test_oidc_gcloud_logging_read_fails_closed_without_platform_namespace(self) -> None:
        harness = _BrokerHarness(self, self.principal)
        env = {EXTRA_PROTECTED_LOG_NAMESPACES_ENV: "ax-system,ate-system"}
        with mock.patch.dict(os.environ, env, clear=False):
            os.environ.pop(PLATFORM_NAMESPACE_ENV, None)
            status, body = harness.post_exec(["gcloud", "logging", "read", "severity>=ERROR"])
            self.assertEqual(status, 403)
            self.assertEqual(body.get("rule"), task_confinement.RULE_PROFILE_LOG_READ)
        self.assertEqual(harness.executor.calls, [])


class AXActiveGrantGateTest(unittest.TestCase):
    """Test AXActiveGrantGate against a real Unix-socket HTTP server."""

    def setUp(self) -> None:
        self.principal = Principal(
            workload=OIDC_WORKLOAD,
            uid=OIDC_UID,
            role=CALLER_ROLE_SHELL,
            auth_source="oidc",
        )

    def test_active_grant_passes_and_binds_principal(self) -> None:
        server = FakeAXGrantsServer.start(self)
        gate = AXActiveGrantGate(socket_path=server.server_address)
        admitted = gate.admit(self.principal)
        self.assertIsNotNone(admitted.ax_grant)
        self.assertEqual(admitted.ax_grant["task_name"], "task-1")
        self.assertEqual(server.requests, [f"/ax-grant?uid={OIDC_UID}"])

    def test_revoked_or_missing_grant_fails_closed(self) -> None:
        server = FakeAXGrantsServer.start(self)
        server.answer = (403, b'{"ok":false,"reason":"grant revoked"}')
        gate = AXActiveGrantGate(socket_path=server.server_address)
        with self.assertRaises(AXGrantRefused) as ctx:
            gate.admit(self.principal)
        self.assertIn("grant revoked", str(ctx.exception))

    def test_invalid_json_or_missing_grant_fails_closed(self) -> None:
        server = FakeAXGrantsServer.start(self)
        gate = AXActiveGrantGate(socket_path=server.server_address)
        for status, payload in (
            (200, b"not-json"),
            (200, b'{"ok":false}'),
            (200, b'{"ok":true}'),
        ):
            with self.subTest(payload=payload):
                server.answer = (status, payload)
                with self.assertRaises(AXGrantRefused):
                    gate.admit(self.principal)

    def test_missing_uid_fails_closed(self) -> None:
        server = FakeAXGrantsServer.start(self)
        gate = AXActiveGrantGate(socket_path=server.server_address)
        no_uid = Principal(workload=OIDC_WORKLOAD, uid="", role=CALLER_ROLE_SHELL, auth_source="oidc")
        with self.assertRaises(AXGrantRefused):
            gate.admit(no_uid)
        self.assertEqual(server.requests, [])

    def test_unavailable_socket_fails_closed(self) -> None:
        gate = AXActiveGrantGate(socket_path="/tmp/nonexistent-ax-grant-socket.sock")
        with self.assertRaises(AXGrantRefused):
            gate.admit(self.principal)

    def test_cluster_mismatch_fails_closed_through_handler(self) -> None:
        server = FakeAXGrantsServer.start(self)
        gate = AXActiveGrantGate(socket_path=server.server_address)
        harness = _BrokerHarness(self, self.principal, ax_grant_gate=gate)
        env = {
            PLATFORM_NAMESPACE_ENV: "kubeagents-system",
            EXTRA_PROTECTED_LOG_NAMESPACES_ENV: "ax-system,ate-system",
            AX_GRANTS_ENFORCE_ENV: "true",
            AX_GRANTS_SOCKET_ENV: server.server_address,
        }
        with mock.patch.dict(os.environ, env, clear=False):
            # Matching cluster passes.
            status, _ = harness.post_exec(
                [
                    "gcloud", "container", "clusters", "describe", "cluster-a",
                    "--project=proj-a", "--location=us-central1",
                ],
                kubeconfig_context="gke_proj-a_us-central1_cluster-a",
            )
            self.assertEqual(status, 200)

            # Mismatched kubeconfigContext is refused.
            status, body = harness.post_exec(
                ["gcloud", "container", "clusters", "list", "--project=proj-a"],
                kubeconfig_context="gke_proj-a_us-central1_cluster-b",
            )
            self.assertEqual(status, 403)
            self.assertEqual(body.get("rule"), RULE_AX_GRANT)

            # Mismatched gcloud container clusters describe is refused.
            status, body = harness.post_exec(
                [
                    "gcloud", "container", "clusters", "describe", "cluster-b",
                    "--project=proj-a", "--location=us-central1",
                ],
            )
            self.assertEqual(status, 403)
            self.assertEqual(body.get("rule"), RULE_AX_GRANT)

            # Mismatched gcloud node-pools --cluster flag is refused.
            status, body = harness.post_exec(
                [
                    "gcloud", "container", "node-pools", "list",
                    "--cluster=cluster-b", "--project=proj-a", "--location=us-central1",
                ],
            )
            self.assertEqual(status, 403)
            self.assertEqual(body.get("rule"), RULE_AX_GRANT)

            # Revoked grant fails closed at authentication.
            server.answer = (403, b'{"ok":false,"reason":"task finished"}')
            status, body = harness.post_exec(["gcloud", "container", "clusters", "list"])
            self.assertEqual(status, 403)
            self.assertEqual(body.get("rule"), RULE_AX_GRANT)
            self.assertIn("task finished", body.get("message", ""))

    def test_check_exec_target_kubectl_context_mismatch(self) -> None:
        grant = {"target_cluster": "gke_proj-a_us-central1_cluster-a"}
        AXActiveGrantGate.check_exec_target(
            grant,
            ["kubectl", "--context=gke_proj-a_us-central1_cluster-a", "get", "pods"],
            None,
        )
        with self.assertRaises(AXGrantRefused):
            AXActiveGrantGate.check_exec_target(
                grant,
                ["kubectl", "--context=gke_proj-a_us-central1_cluster-b", "get", "pods"],
                None,
            )


if __name__ == "__main__":
    unittest.main()
