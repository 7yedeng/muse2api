"""Lost refusal delivery resolves only through the original authenticated lookup."""
from copy import deepcopy
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import socket
import sys
import threading
import unittest
from unittest.mock import patch
from urllib.error import HTTPError, URLError
from urllib.parse import urlsplit
from urllib.request import Request

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import muse_cloud as c
import muse_project as p
import test_not_dispatched as refusal
from test_project import Response

TASK, proof_headers = refusal.TASK, refusal.proof_headers


class LookupAPI(refusal.RefusalAPI):
    def __init__(self):
        super().__init__()
        self.refusals = {}
        self.lookup_edit = None
        self.lookup_headers = proof_headers()
        self.lookup_status = 200
        self.lookup_source = None
        self.with_source = True

    def open(self, req, timeout=None):
        path = urlsplit(req.full_url).path
        headers = {key.lower(): value for key, value in req.header_items()}
        if self.reject and req.method == "POST" and path in c.CREATION_PATHS:
            cid, rid = headers.get("x-muse-conversation-id"), headers.get("idempotency-key")
            self.calls.append((req.method, path, headers, req.data))
            self.refusals[(cid, rid)] = {"object": "muse.operation", "state": "not_dispatched",
                "dispatch_state": "not_dispatched", "billing_task_id": TASK,
                "conversation_id": cid, "request_id": rid}
            raise URLError("simulated lost POST refusal response")
        if req.method == "GET" and path.endswith("/operation"):
            cid, rid = path.split("/")[4], headers.get("idempotency-key")
            value = deepcopy(self.refusals.get((cid, rid)))
            if value is not None:
                self.calls.append((req.method, path, headers, req.data))
                if self.lookup_edit:
                    self.lookup_edit(value)
                response = Response(value)
                response.status = self.lookup_status
                response.headers = self.lookup_headers
                response.headers["Content-Type"] = "application/json"
                if self.with_source:
                    response.geturl = lambda: self.lookup_source or req.full_url
                return response
        return super().open(req, timeout)


class Tests(unittest.TestCase):
    args = refusal.Tests.args
    posts = refusal.Tests.posts
    receipt_path = refusal.Tests.receipt_path
    submit_error = refusal.Tests.submit_error
    tearDown = refusal.Tests.tearDown

    def setUp(self):
        refusal.Tests.setUp(self)
        self.api = LookupAPI()
        self.client = c.Client(key_loader=lambda: "offline-sensitive-key", opener=self.api,
            state_dir=self.root / "lookup-canonical")
        self.project = p.Project(self.root / "lookup-project.json", self.client)
        self.project.create("lookup synthetic")

    def test_lost_post_refusal_lookup_then_local_terminal_preserves_canonical_bytes(self):
        error = self.submit_error()
        self.assertTrue(error.unknown)
        original = self.receipt_path().read_bytes()
        self.assertEqual("delivery_unknown_or_rejected", p.read_json(self.receipt_path())["state"])
        summary = self.project.resume("rejected-001", recover=True)
        op = summary["operations"][0]
        self.assertEqual("not_dispatched", op["state"])
        self.assertEqual(TASK, op["billing_task_id"])
        self.assertEqual(p.digest(original), op["resolution"]["canonical_receipt_sha256"])
        self.assertEqual(original, self.receipt_path().read_bytes())
        before = len(self.api.calls)
        restarted = p.Project(self.project.path, self.client)
        self.assertEqual("not_dispatched", restarted.resume("rejected-001", recover=True, wait=True)["operations"][0]["state"])
        self.assertEqual(before, len(self.api.calls))
        restarted.submit("image", self.args())
        self.assertEqual(1, len(self.posts()))
        self.api.reject = False
        result = restarted.submit("image", self.args("explicit-new-002"))
        self.assertEqual("completed", result["operations"][-1]["state"])
        self.assertEqual(2, len(self.posts()))
        self.assertEqual(original, self.receipt_path().read_bytes())
        self.assertEqual(0, self.api.recoveries)

    def test_unproven_or_mismatched_lookup_never_resolves(self):
        variants = [
            ("missing-head", lambda a: setattr(a, "lookup_headers", proof_headers(state=None))),
            ("duplicate-head", lambda a: a.lookup_headers.add_header("X-Muse-Billing-Task", "e" * 64)),
            ("wrong-source", lambda a: setattr(a, "lookup_source", "https://other.example/v1/muse/conversations/x/operation")),
            ("source-missing", lambda a: setattr(a, "with_source", False)),
            ("202", lambda a: setattr(a, "lookup_status", 202)),
            ("cid", lambda a: setattr(a, "lookup_edit", lambda v: v.update(conversation_id="mcv-" + "f" * 48))),
            ("rid", lambda a: setattr(a, "lookup_edit", lambda v: v.update(request_id="different-rid"))),
            ("task", lambda a: setattr(a, "lookup_edit", lambda v: v.update(billing_task_id="e" * 64))),
            ("state", lambda a: setattr(a, "lookup_edit", lambda v: v.update(state="unknown"))),
            ("turn", lambda a: setattr(a, "lookup_edit", lambda v: v.update(turn_id="mtu-" + "f" * 48))),
            ("muse", lambda a: setattr(a, "lookup_edit", lambda v: v.update(muse={"state": "unknown"}))),
            ("status", lambda a: setattr(a, "lookup_edit", lambda v: v.update(status="unknown"))),
            ("binding", lambda a: setattr(a, "lookup_edit", lambda v: v.update(binding={"conversation_id": "mcv-" + "f" * 48}))),
            ("close-pending", lambda a: setattr(a, "lookup_edit", lambda v: v.update(billing={"state": "close_pending", "request_id": TASK}))),
        ]
        for index, (name, edit) in enumerate(variants):
            with self.subTest(name=name):
                self.api.lookup_headers = proof_headers()
                self.api.lookup_edit = self.api.lookup_source = None
                self.api.lookup_status, self.api.with_source = 200, True
                self.project = p.Project(self.root / ("invalid-lookup-" + str(index) + ".json"), self.client)
                self.project.create("lookup synthetic")
                self.submit_error("invalid-" + str(index))
                original = self.receipt_path("invalid-" + str(index)).read_bytes()
                edit(self.api)
                with self.assertRaises(c.CloudError) as got:
                    self.project.resume("invalid-" + str(index))
                self.assertTrue(got.exception.unknown)
                self.assertNotIn("resolution", p.read_json(self.project.path)["operations"]["invalid-" + str(index)])
                self.assertEqual(original, self.receipt_path("invalid-" + str(index)).read_bytes())

    def test_saved_resolution_tampering_fails_closed_without_http(self):
        self.submit_error(); self.project.resume("rejected-001")
        original = p.read_json(self.project.path)
        canonical = self.receipt_path().read_bytes()
        edits = [
            lambda r: r.update(input_sha256="0" * 64),
            lambda r: r.update(canonical_receipt_sha256="0" * 64),
            lambda r: r["proof"].update(scope_sha256="0" * 64),
            lambda r: r["proof"].update(origin="https://other.example"),
            lambda r: r["proof"]["binding"].update(expected_revision=99),
            lambda r: r["proof"].update(http_status=202),
        ]
        for edit in edits:
            manifest = deepcopy(original); edit(manifest["operations"]["rejected-001"]["resolution"])
            p.atomic_json(self.project.path, manifest); before = len(self.api.calls)
            with self.assertRaises(c.CloudError) as got:
                p.Project(self.project.path, self.client).resume("rejected-001")
            self.assertTrue(got.exception.unknown)
            self.assertEqual(before, len(self.api.calls))
            self.assertEqual(canonical, self.receipt_path().read_bytes())

    def test_plain_dict_lookalike_is_not_authenticated_lookup_proof(self):
        self.submit_error()
        cid = self.project.data["conversation"]["id"]
        lookalike = deepcopy(self.api.refusals[(cid, "rejected-001")])
        with patch.object(self.client, "with_options") as options:
            options.return_value.request.return_value = lookalike
            with self.assertRaises(c.CloudError) as got:
                self.project.resume("rejected-001")
        self.assertEqual("operation_lookup_binding_mismatch", got.exception.code)
        self.assertNotIn("resolution", p.read_json(self.project.path)["operations"]["rejected-001"])

    def test_real_loopback_lost_post_and_original_get_lookup(self):
        backend = LookupAPI()
        class Handler(BaseHTTPRequestHandler):
            def handle_request(self):
                data = self.rfile.read(int(self.headers.get("Content-Length", "0"))) if self.command == "POST" else None
                req = Request(c.BASE_URL + self.path, data=data, headers=dict(self.headers.items()), method=self.command)
                try:
                    response = backend.open(req)
                except URLError as exc:
                    if isinstance(exc, HTTPError):
                        body = exc.read(); self.send_response(exc.code)
                        for name, value in exc.headers.items(): self.send_header(name, value)
                        self.send_header("Content-Length", str(len(body))); self.end_headers(); self.wfile.write(body)
                    else:
                        self.close_connection = True
                        self.connection.shutdown(socket.SHUT_RDWR); self.connection.close()
                    return
                body = response.read(); self.send_response(response.status)
                for name, value in response.headers.items():
                    if name.lower() != "content-length": self.send_header(name, value)
                self.send_header("Content-Length", str(len(body))); self.end_headers(); self.wfile.write(body)
            do_POST = do_GET = handle_request
            def log_message(self, *args): pass
        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True); thread.start()
        try:
            with patch.object(c, "BASE_URL", "http://127.0.0.1:" + str(server.server_port)):
                client = c.Client(key_loader=lambda: "real-loopback-fake-key", state_dir=self.root / "real-lookup")
                project = p.Project(self.root / "real-lookup.json", client); project.create("offline")
                with self.assertRaises(c.CloudError) as got:
                    project.submit("image", self.args("lost-proof"))
                self.assertTrue(got.exception.unknown)
                receipt_path = client.state_dir / client.scope / (p.digest(b"lost-proof") + ".json")
                original = receipt_path.read_bytes()
                result = project.resume("lost-proof", recover=True)
                self.assertEqual("not_dispatched", result["operations"][0]["state"])
                before = len(backend.calls)
                restarted = p.Project(project.path, client); restarted.resume("lost-proof", recover=True)
                self.assertEqual(before, len(backend.calls))
                restarted.submit("image", self.args("lost-proof"))
                backend.reject = False
                self.assertEqual("completed", restarted.submit("image", self.args("explicit-new"))["operations"][-1]["state"])
                self.assertEqual(original, receipt_path.read_bytes())
                posts = [call for call in backend.calls if call[0] == "POST" and call[1] in c.CREATION_PATHS]
                self.assertEqual(2, len(posts))
        finally:
            server.shutdown(); server.server_close(); thread.join(2)


if __name__ == "__main__":
    unittest.main()
