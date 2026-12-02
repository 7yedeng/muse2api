"""Explicit refusal proof is execution evidence, never a payment receipt."""
import argparse
from copy import deepcopy
from email.message import Message
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from io import BytesIO
import json
from pathlib import Path
import sys
import tempfile
import threading
import unittest
from unittest.mock import patch
from urllib.error import HTTPError, URLError
from urllib.parse import urlsplit

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import muse_cloud as c
import muse_project as p
from test_project import API, Response

TASK = "d" * 64
PATH = "/v1/images/generations"


def proof_headers(state="not_dispatched", task=TASK):
    headers = Message()
    if state is not None:
        headers.add_header("X-Muse-Dispatch-State", state)
    if task is not None:
        headers.add_header("X-Muse-Billing-Task", task)
    return headers


class RefusalAPI(API):
    def __init__(self):
        super().__init__()
        self.reject = True
        self.status = 429
        self.headers = proof_headers()
        self.value = {"error": {"code": "gateway_busy", "message": "private upstream prompt key must stay private"}}
        self.source_url = None
        self.transport_error = False
        self.error_bytes = None

    def open(self, req, timeout=None):
        path = urlsplit(req.full_url).path
        if self.reject and req.method == "POST" and path in c.CREATION_PATHS:
            headers = {key.lower(): value for key, value in req.header_items()}
            self.calls.append((req.method, path, headers, req.data))
            if self.transport_error:
                raise URLError("private transport detail")
            if self.status < 400:
                response = Response(self.value)
                response.status, response.headers = self.status, self.headers
                return response
            raise HTTPError(self.source_url or req.full_url, self.status, "private reason",
                self.headers, BytesIO(self.error_bytes if self.error_bytes is not None else c.canonical(self.value)))
        return super().open(req, timeout)


class Tests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.root = Path(self.temp.name)
        self.api = RefusalAPI()
        self.client = c.Client(key_loader=lambda: "offline-sensitive-key", opener=self.api,
            state_dir=self.root / "canonical")
        self.project = p.Project(self.root / "project.json", self.client)
        self.project.create("synthetic")

    def tearDown(self):
        self.temp.cleanup()

    def args(self, rid="rejected-001"):
        return argparse.Namespace(prompt="Synthetic blue block.", request_id=rid, n=1, reference=None,
            data_image=None, file_id=None, image_url=None, output_dir=None)

    def posts(self):
        return [call for call in self.api.calls if call[0] == "POST" and call[1] in c.CREATION_PATHS]

    def receipt_path(self, rid="rejected-001"):
        return self.client.state_dir / self.client.scope / (p.digest(rid.encode()) + ".json")

    def submit_error(self, rid="rejected-001"):
        with self.assertRaises(c.CloudError) as got:
            self.project.submit("image", self.args(rid))
        return got.exception

    def test_explicit_http_refusal_is_terminal_and_keeps_original_fingerprint(self):
        error = self.submit_error()
        self.assertFalse(error.unknown)
        self.assertEqual("not_dispatched", error.dispatch_proof["dispatch_state"])
        self.assertEqual(TASK, error.dispatch_proof["billing_task_id"])
        saved = p.read_json(self.project.path)["operations"]["rejected-001"]
        receipt = p.read_json(self.receipt_path())
        self.assertEqual("not_dispatched", saved["state"])
        self.assertEqual("not_dispatched", receipt["state"])
        expected = p.digest(c.canonical({"version": 2, "path": PATH,
            "body_sha256": p.digest(self.posts()[0][3]), **saved["binding"]}))
        self.assertEqual(expected, receipt["input_sha256"])
        self.assertEqual(expected, saved["input_sha256"])
        self.assertEqual("Synthetic blue block.", saved["input"]["prompt"])
        self.assertNotIn("muse", receipt)
        self.assertNotIn("refunded", json.dumps(receipt))
        summary = c.error_summary(error)
        self.assertEqual("not_dispatched", summary["dispatch_state"])
        self.assertNotIn("billing", summary)
        self.assertNotIn("refunded", json.dumps(summary))
        for secret in ("offline-sensitive-key", "private upstream", "private reason"):
            self.assertNotIn(secret, self.receipt_path().read_text())
            self.assertNotIn(secret, self.project.path.read_text())

    def test_resume_terminal_receipt_is_local_even_with_recover_and_wait(self):
        self.submit_error()
        original = self.receipt_path().read_bytes()
        self.project = p.Project(self.project.path, self.client)
        before = len(self.api.calls)
        result = self.project.resume("rejected-001", recover=True, wait=True)
        self.assertEqual("not_dispatched", result["operations"][0]["state"])
        self.assertEqual(before, len(self.api.calls))
        self.assertEqual(original, self.receipt_path().read_bytes())

    def test_same_rid_never_posts_again_and_new_explicit_rid_can_continue(self):
        self.submit_error()
        original = self.receipt_path().read_bytes()
        result = self.project.submit("image", self.args())
        self.assertEqual("not_dispatched", result["operations"][0]["state"])
        self.assertEqual(1, len(self.posts()))
        saved = p.read_json(self.project.path)["operations"]["rejected-001"]
        value = json.loads(self.posts()[0][3])
        before = len(self.api.calls)
        with self.assertRaises(c.CloudError) as got:
            self.client.with_options(**saved["binding"]).create(PATH, value, [], "rejected-001")
        self.assertFalse(got.exception.unknown)
        self.assertEqual("request_not_dispatched_do_not_resubmit", got.exception.code)
        self.assertEqual(before, len(self.api.calls))
        self.api.reject = False
        before = len(self.api.calls)
        result = self.project.submit("image", self.args("new-authorized-002"))
        self.assertEqual("completed", result["operations"][-1]["state"])
        new_calls = self.api.calls[before:]
        self.assertTrue(any(method == "GET" and path.startswith("/v1/muse/conversations/") for method, path, *_ in new_calls))
        self.assertEqual(2, len(self.posts()))
        self.assertEqual(original, self.receipt_path().read_bytes())

    def test_no_proof_old_unknown_receipt_is_never_upgraded_or_rewritten(self):
        self.api.headers = Message()
        error = self.submit_error()
        self.assertTrue(error.unknown)
        original = self.receipt_path().read_bytes()
        self.api.headers = proof_headers()
        with self.assertRaises(c.CloudError) as got:
            self.project.resume("rejected-001")
        self.assertEqual("operation_delivery_unknown_keep_rid", got.exception.code)
        self.assertEqual(original, self.receipt_path().read_bytes())
        with self.assertRaises(c.CloudError) as got:
            self.project.submit("image", self.args("new-blocked"))
        self.assertEqual("project_has_unresolved_operation_do_not_create", got.exception.code)
        self.assertEqual(1, len(self.posts()))

    def test_missing_invalid_duplicate_and_untrusted_source_proof_remain_unknown(self):
        variants = []
        variants.append(("missing-state", proof_headers(state=None), None))
        variants.append(("missing-task", proof_headers(task=None), None))
        variants.append(("bad-state", proof_headers(state="unknown"), None))
        variants.append(("upper-task", proof_headers(task="D" * 64), None))
        variants.append(("invalid-task", proof_headers(task="private-invalid"), None))
        duplicate = proof_headers(); duplicate.add_header("X-Muse-Dispatch-State", "not_dispatched")
        variants.append(("duplicate-state", duplicate, None))
        duplicate = proof_headers(); duplicate.add_header("X-Muse-Billing-Task", "e" * 64)
        variants.append(("duplicate-task", duplicate, None))
        variants.append(("collapsed-mapping", {"X-Muse-Dispatch-State": "not_dispatched", "X-Muse-Billing-Task": TASK}, None))
        variants.append(("wrong-origin", proof_headers(), "https://untrusted.example/v1/images/generations"))
        variants.append(("wrong-path", proof_headers(), c.BASE_URL + "/v1/videos"))
        wrong_binding = proof_headers(); wrong_binding.add_header("X-Muse-Conversation-Id", "mcv-" + "f" * 48)
        variants.append(("wrong-header-binding", wrong_binding, None))
        previous_turn = proof_headers(); previous_turn.add_header("X-Muse-Turn-Id", "mtu-" + "f" * 48)
        variants.append(("existing-turn-header", previous_turn, None))
        for index, (name, headers, source) in enumerate(variants):
            with self.subTest(name=name):
                self.api.headers, self.api.source_url = headers, source
                error = self.submit_error("invalid-" + str(index))
                self.assertTrue(error.unknown)
                self.assertIsNone(error.dispatch_proof)
                self.assertEqual("delivery_unknown_or_rejected", p.read_json(self.receipt_path("invalid-" + str(index)))["state"])
                # Independent project avoids using a new RID around a pending task.
                self.project = p.Project(self.root / ("project-next-" + str(index) + ".json"), self.client)
                self.project.create("synthetic")

    def test_502_timeout_and_202_cannot_become_not_dispatched(self):
        for index, scenario in enumerate(("502", "timeout", "202")):
            with self.subTest(scenario=scenario):
                self.api.status = 502 if scenario == "502" else 202 if scenario == "202" else 429
                self.api.transport_error = scenario == "timeout"
                error = self.submit_error("uncertain-" + str(index))
                self.assertTrue(error.unknown)
                self.assertIsNone(error.dispatch_proof)
                self.assertNotEqual("not_dispatched", p.read_json(self.receipt_path("uncertain-" + str(index)))["state"])
                self.project = p.Project(self.root / ("uncertain-next-" + str(index) + ".json"), self.client)
                self.project.create("synthetic")

    def test_oversized_or_duplicate_json_cannot_hide_a_contradiction(self):
        for index, raw in enumerate((c.canonical({"error": {"code": "gateway_busy"}}) + b" " * (64 * 1024),
                b'{"state":"unknown","state":"failed","error":{"code":"gateway_busy"}}')):
            with self.subTest(index=index):
                self.api.error_bytes = raw
                error = self.submit_error("ambiguous-" + str(index))
                self.assertTrue(error.unknown)
                self.assertIsNone(error.dispatch_proof)
                self.project = p.Project(self.root / ("ambiguous-next-" + str(index) + ".json"), self.client)
                self.project.create("synthetic")

    def test_pending_unknown_turn_and_mismatched_body_refuse_fake_proof(self):
        cid = self.project.data["conversation"]["id"]
        meta = {"conversation_id": cid, "turn_id": "mtu-" + "a" * 48,
            "revision": 1, "confirmed_revision": 0, "state": "unknown"}
        cases = [
            {"error": {"code": "creative_operation_pending"}},
            {"error": {"code": "idempotency_conflict"}},
            {"error": {"code": "gateway_busy"}, "muse": meta},
            {"error": {"code": "gateway_busy"}, "state": "unknown"},
            {"error": {"code": "gateway_busy"}, "id": "video-" + "a" * 48},
            {"error": {"code": "gateway_busy"}, "billing_task_id": "e" * 64},
            {"error": {"code": "gateway_busy"}, "conversation_id": "mcv-" + "f" * 48},
            {"error": {"code": "gateway_busy"}, "binding": {"conversation_id": "mcv-" + "f" * 48, "expected_revision": 0}},
            {"error": {"code": "gateway_busy"}, "billing": {"state": "running", "request_id": TASK}},
        ]
        for index, value in enumerate(cases):
            with self.subTest(index=index):
                self.api.value = value
                error = self.submit_error("contradictory-" + str(index))
                self.assertTrue(error.unknown)
                self.assertIsNone(error.dispatch_proof)
                self.project = p.Project(self.root / ("contradictory-next-" + str(index) + ".json"), self.client)
                self.project.create("synthetic")

    def test_saved_cross_binding_or_proof_tampering_blocks_without_network(self):
        self.submit_error()
        original = p.read_json(self.receipt_path())
        edits = [
            lambda r: r["binding"].update(conversation_id="mcv-" + "b" * 48),
            lambda r: r["dispatch_proof"]["binding"].update(expected_revision=99),
            lambda r: r["dispatch_proof"].update(scope_sha256="0" * 64),
            lambda r: r["dispatch_proof"].update(origin="https://other.example"),
            lambda r: r["dispatch_proof"].update(path="/v1/videos"),
            lambda r: r["dispatch_proof"].update(input_sha256="0" * 64),
            lambda r: r["dispatch_proof"].update(request_id_sha256="0" * 64),
            lambda r: r.update(muse={"state": "unknown"}),
        ]
        for edit in edits:
            record = deepcopy(original); edit(record); p.atomic_json(self.receipt_path(), record)
            before = len(self.api.calls)
            with self.assertRaises(c.CloudError) as got:
                p.Project(self.project.path, self.client).resume("rejected-001")
            self.assertTrue(got.exception.unknown)
            self.assertEqual(before, len(self.api.calls))
        p.atomic_json(self.receipt_path(), original)

    def test_financial_error_is_separate_and_proof_does_not_claim_refund(self):
        self.api.status = 503
        self.api.value = {"error": {"code": "muse_financial_close_pending", "message": "private DB detail"},
            "billing": {"state": "close_pending", "request_id": TASK}}
        error = self.submit_error()
        self.assertFalse(error.unknown)
        self.assertEqual("muse_financial_close_pending", error.code)
        self.assertEqual({"state": "close_pending", "request_id": TASK}, error.billing)
        self.assertIsNone(error.muse)
        receipt = p.read_json(self.receipt_path())
        self.assertEqual("close_pending", receipt["billing"]["state"])
        self.assertEqual("not_dispatched", receipt["state"])
        self.assertNotIn("muse", receipt)
        self.assertNotIn("refunded", json.dumps(receipt))
        summary = c.error_summary(error)
        self.assertEqual("close_pending", summary["billing"]["state"])
        self.assertEqual("not_dispatched", summary["dispatch_state"])

    def test_financial_pending_without_proof_keeps_execution_fence_and_safe_metadata(self):
        self.api.status, self.api.headers = 402, Message()
        self.api.value = {"error": {"code": "muse_settlement_pending", "message": "private balance detail"},
            "billing": {"state": "measurement_pending", "request_id": TASK, "secret": "never save"}}
        error = self.submit_error()
        self.assertTrue(error.unknown)
        self.assertEqual("muse_settlement_pending", error.code)
        self.assertEqual({"state": "measurement_pending", "request_id": TASK}, error.billing)
        self.assertIsNone(error.muse)
        self.assertNotIn("secret", self.receipt_path().read_text())
        self.assertEqual("unknown", p.read_json(self.project.path)["operations"]["rejected-001"]["state"])
        with self.assertRaises(c.CloudError):
            c.safe_muse_meta({"state": "payment_pending"})

    def test_real_loopback_http_proof_and_duplicate_header_rejection(self):
        for duplicate in (False, True):
            with self.subTest(duplicate=duplicate):
                calls = []
                class Handler(BaseHTTPRequestHandler):
                    def do_POST(self):
                        calls.append((self.path, self.headers.get("Authorization")))
                        self.rfile.read(int(self.headers.get("Content-Length", "0")))
                        body = c.canonical({"error": {"code": "gateway_busy", "message": "private real HTTP body"}})
                        self.send_response(429)
                        self.send_header("X-Muse-Dispatch-State", "not_dispatched")
                        self.send_header("X-Muse-Billing-Task", TASK)
                        if duplicate:
                            self.send_header("X-Muse-Billing-Task", "e" * 64)
                        self.send_header("Content-Type", "application/json")
                        self.send_header("Content-Length", str(len(body)))
                        self.end_headers(); self.wfile.write(body)
                    def log_message(self, *args):
                        pass
                server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
                thread = threading.Thread(target=server.serve_forever, daemon=True); thread.start()
                try:
                    with patch.object(c, "BASE_URL", "http://127.0.0.1:" + str(server.server_port)):
                        client = c.Client(key_loader=lambda: "loopback-only-fake-key", state_dir=self.root / "real-http")
                        with self.assertRaises(c.CloudError) as got:
                            client.create(PATH, {"prompt": "synthetic"}, [], "loopback-001")
                        self.assertEqual(duplicate, got.exception.unknown)
                        self.assertEqual(not duplicate, got.exception.dispatch_proof is not None)
                        with self.assertRaises(c.CloudError):
                            client.create(PATH, {"prompt": "synthetic"}, [], "loopback-001")
                        self.assertEqual(1, len(calls))
                        self.assertEqual("Bearer " + "loopback-only-fake-key", calls[0][1])
                finally:
                    server.shutdown(); server.server_close(); thread.join(2)


if __name__ == "__main__":
    unittest.main()
