"""Offline protocol acceptance: no real configuration, key or model requests."""
import argparse
from copy import deepcopy
from email import message_from_bytes
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import sys
import tempfile
import threading
import time
import unittest
from unittest.mock import patch
from urllib.error import HTTPError, URLError
from urllib.parse import urlsplit
from urllib.request import Request

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import muse_cloud as c
import muse_project as p
from test_project import API, PNG, Response


class AsyncAPI(API):
    def __init__(self, enabled=True):
        super().__init__()
        self.enabled = enabled
        self.release = None
        self.pending = {}
        self.finished = {}
        self.missing_result = False

    def open(self, req, timeout=None):
        path = urlsplit(req.full_url).path
        if path == "/v1/muse/capabilities":
            response = super().open(req, timeout)
            value = json.loads(response.read())
            value["async_images"] = self.enabled
            return Response(value)
        if (req.method == "POST" and path in ("/v1/images/generations", "/v1/images/edits")
                and (b'"async":true' in req.data or b'name="async"\r\n\r\ntrue\r\n' in req.data)):
            lost, self.lose_next = self.lose_next, False
            response = super().open(req, timeout)
            result = json.loads(response.read())
            meta = result["muse"]
            meta["async"] = True
            tid = meta["turn_id"]
            final = {"id": tid, "object": "muse.turn", "kind": "image", "async": True,
                "state": "completed", "muse": deepcopy(meta), "result": result}
            running = {**meta, "confirmed_revision": meta["revision"] - 1, "state": "running"}
            ack = {"id": tid, "object": "muse.turn", "kind": "image", "state": "running",
                "async": True, "muse": running, "created_at": 1, "progress": 0, "references": []}
            self.pending[tid], self.finished[tid] = ack, final
            self.turns[tid] = ack
            self.conversations[meta["conversation_id"]]["public"].update(
                confirmed_revision=running["confirmed_revision"], state="running")
            if lost:
                raise URLError("simulated response lost")
            response = Response(ack)
            response.status = 202
            return response
        if req.method == "GET" and path.startswith("/v1/muse/turns/"):
            tid = path.split("/")[4]
            if tid in self.pending:
                headers = {key.lower(): value for key, value in req.header_items()}
                self.calls.append((req.method, path, headers, req.data))
                if self.release is not None and not self.release.is_set():
                    return Response(self.pending[tid])
                final = deepcopy(self.finished[tid])
                if self.missing_result:
                    final.pop("result")
                meta = final["muse"]
                self.conversations[meta["conversation_id"]]["public"].update(
                    revision=meta["revision"], confirmed_revision=meta["confirmed_revision"], state="ready")
                self.turns[tid] = final
                return Response(final)
        return super().open(req, timeout)


class Tests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.root = Path(self.temp.name)
        self.api = AsyncAPI()
        self.client = c.Client(key_loader=lambda: "offline-fake-key", opener=self.api,
            state_dir=self.root / "canonical")
        self.project = p.Project(self.root / "project.json", self.client)
        self.project.create("offline")

    def tearDown(self):
        self.temp.cleanup()

    def args(self, rid="async-001", **kwargs):
        values = dict(prompt="A blue wooden block.", request_id=rid, n=1, reference=None,
            data_image=None, file_id=None, image_url=None, output_dir=None)
        values.update(kwargs)
        return argparse.Namespace(**values)

    def posts(self):
        return [call for call in self.api.calls if call[0] == "POST" and call[1] in
            ("/v1/images/generations", "/v1/images/edits", "/v1/videos")]

    def receipt_path(self, rid="async-001"):
        return self.client.state_dir / self.client.scope / (p.digest(rid.encode()) + ".json")

    def assertCode(self, code, action):
        with self.assertRaises(c.CloudError) as error:
            action()
        self.assertEqual(code, error.exception.code)

    def test_new_json_async_waits_for_real_data_with_one_post(self):
        result = self.project.submit("image", self.args())
        op = result["operations"][0]
        self.assertEqual("async", op["delivery_mode"])
        self.assertEqual("completed", op["state"])
        self.assertTrue(Path(op["outputs"][0]["output"]).is_file())
        self.assertEqual(1, len(self.posts()))
        self.assertIs(json.loads(self.posts()[0][3])["async"], True)
        receipt = p.read_json(self.receipt_path())
        self.assertEqual("muse.turn", receipt["result"]["object"])
        self.assertNotIn("data", receipt["result"])
        saved = p.read_json(self.project.path)["operations"]["async-001"]
        expected = p.digest(c.canonical({"version": 2, "path": saved["path"],
            "body_sha256": p.digest(self.posts()[0][3]), **saved["binding"]}))
        self.assertEqual(expected, saved["input_sha256"])
        self.assertEqual(expected, receipt["input_sha256"])
        self.assertTrue(any(call[0] == "GET" and call[1].startswith("/v1/muse/turns/") for call in self.api.calls))

    def test_json_and_multipart_edit_send_native_boolean(self):
        self.project.submit("image", self.args())
        fid = p.read_json(self.project.path)["operations"]["async-001"]["result"]["data"][0]["file_id"]
        self.project.submit("edit", self.args("async-json-edit", file_id=[fid]))
        self.assertIs(json.loads(self.posts()[1][3])["async"], True)
        image = self.root / "input.png"
        image.write_bytes(PNG)
        self.project.submit("edit", self.args("async-multipart-edit", reference=[str(image)]))
        post = self.posts()[2]
        parsed = message_from_bytes(("Content-Type: " + post[2]["content-type"] + "\r\n\r\n").encode() + post[3])
        values = {part.get_param("name", header="content-disposition"): part.get_payload(decode=True)
            for part in parsed.get_payload()}
        self.assertEqual(b"true", values["async"])
        self.assertEqual(PNG, values["input_reference"])
        self.assertEqual(3, len(self.posts()))

    def test_async_capability_must_be_exact_true_and_video_is_unchanged(self):
        self.api.enabled = 1
        self.project.submit("image", self.args())
        self.assertNotIn("async", json.loads(self.posts()[0][3]))
        self.assertEqual("sync", p.read_json(self.project.path)["operations"]["async-001"]["delivery_mode"])
        self.api.enabled = True
        self.project.submit("video", self.args("video-001"))
        self.assertNotIn("async", json.loads(self.posts()[1][3]))
        op = p.read_json(self.project.path)["operations"]["video-001"]
        self.assertNotIn("delivery_mode", op)
        self.assertNotIn("async", op["result"].get("muse", {}))

    def test_async_ack_is_not_image_even_when_top_state_completed(self):
        self.api.release = threading.Event()
        original = self.project.resume
        with patch.object(self.project, "resume", return_value={"paused": True}) as resume:
            self.assertEqual({"paused": True}, self.project.submit("image", self.args()))
            self.assertEqual(900, resume.call_args.kwargs["timeout"])
            self.assertIs(resume.call_args.kwargs["wait"], True)
        op = p.read_json(self.project.path)["operations"]["async-001"]
        self.assertEqual("in_progress", op["state"])
        self.assertEqual([], op["outputs"])
        ack = deepcopy(op["result"])
        ack["state"] = ack["muse"]["state"] = "completed"
        ack["muse"]["confirmed_revision"] = ack["muse"]["revision"]
        self.project.accept(self.project.data["operations"]["async-001"], ack)
        self.assertEqual("in_progress", p.read_json(self.project.path)["operations"]["async-001"]["state"])
        self.api.release.set()
        self.assertEqual("completed", original("async-001")["operations"][0]["state"])

    def test_completed_get_missing_real_data_blocks_and_never_downloads(self):
        self.api.missing_result = True
        self.assertCode("project_completed_image_result_missing", lambda: self.project.submit("image", self.args()))
        op = p.read_json(self.project.path)["operations"]["async-001"]
        self.assertEqual("needs_reconciliation", op["state"])
        self.assertEqual([], op["outputs"])
        self.assertCode("project_has_unresolved_operation_do_not_create",
            lambda: self.project.submit("image", self.args("async-002")))
        self.assertEqual(1, len(self.posts()))

    def test_repeated_resume_keeps_final_result_and_revision_with_initial_receipt(self):
        first = self.project.submit("image", self.args())
        receipt_bytes = self.receipt_path().read_bytes()
        self.api.enabled = False
        restarted = p.Project(self.project.path, self.client)
        again = restarted.submit("image", self.args())
        self.assertEqual(first["operations"][0]["result"], again["operations"][0]["result"])
        self.assertEqual(1, again["conversation"]["confirmed_revision"])
        self.assertEqual(receipt_bytes, self.receipt_path().read_bytes())
        self.assertEqual(1, len(self.posts()))

    def test_old_rid_capability_upgrade_preserves_original_hash_and_receipt_bytes(self):
        self.api.enabled = False
        self.project.submit("image", self.args())
        # Pre-upgrade manifests did not record delivery_mode at all.
        self.project.data["operations"]["async-001"].pop("delivery_mode")
        self.project.save()
        before = deepcopy(self.project.data["operations"]["async-001"])
        original_receipt = self.receipt_path().read_bytes()
        self.api.enabled = True
        start = len(self.api.calls)
        result = p.Project(self.project.path, self.client).submit("image", self.args())
        after = p.read_json(self.project.path)["operations"]["async-001"]
        self.assertEqual("completed", result["operations"][0]["state"])
        self.assertNotIn("delivery_mode", after)
        for key in ("input_sha256", "intent_sha256", "binding", "canonical_receipt"):
            self.assertEqual(before[key], after[key])
        self.assertEqual(original_receipt, self.receipt_path().read_bytes())
        self.assertTrue(all(call[0] == "GET" for call in self.api.calls[start:]))
        self.assertEqual(1, len(self.posts()))
        self.assertCode("project_request_id_input_changed", lambda: self.project.submit("image",
            self.args(prompt="Different intent")))

    def test_unknown_old_rid_upgrade_only_queries_original_operation(self):
        self.api.enabled = False
        self.api.lose_next = True
        self.assertCode("transport_failed", lambda: self.project.submit("image", self.args()))
        old = deepcopy(p.read_json(self.project.path)["operations"]["async-001"])
        old_receipt = self.receipt_path().read_bytes()
        self.api.enabled = True
        start = len(self.api.calls)
        result = p.Project(self.project.path, self.client).submit("image", self.args())
        self.assertEqual("completed", result["operations"][0]["state"])
        self.assertTrue(all(call[0] == "GET" for call in self.api.calls[start:]))
        self.assertTrue(any(call[1].endswith("/operation") for call in self.api.calls[start:]))
        self.assertEqual(old["input_sha256"], p.read_json(self.project.path)["operations"]["async-001"]["input_sha256"])
        self.assertEqual(old_receipt, self.receipt_path().read_bytes())
        self.assertEqual(1, len(self.posts()))

    def test_unknown_async_lost_ack_recovers_by_get_without_resubmit(self):
        self.api.lose_next = True
        self.assertCode("transport_failed", lambda: self.project.submit("image", self.args()))
        before = self.receipt_path().read_bytes()
        self.api.enabled = False
        result = p.Project(self.project.path, self.client).submit("image", self.args())
        self.assertEqual("completed", result["operations"][0]["state"])
        self.assertEqual(before, self.receipt_path().read_bytes())
        self.assertEqual(1, len(self.posts()))

    def test_unknown_old_operation_not_found_is_never_upgraded_or_reposted(self):
        self.api.enabled = False
        self.api.lose_next = True
        self.assertCode("transport_failed", lambda: self.project.submit("image", self.args()))
        before = self.receipt_path().read_bytes()
        old = deepcopy(p.read_json(self.project.path)["operations"]["async-001"])
        self.api.enabled, self.api.unknown_lookup = True, True
        self.assertCode("operation_delivery_unknown_keep_rid", lambda: self.project.submit("image", self.args()))
        after = p.read_json(self.project.path)["operations"]["async-001"]
        self.assertEqual("needs_reconciliation", after["state"])
        self.assertEqual("sync", after["delivery_mode"])
        self.assertEqual(old["input_sha256"], after["input_sha256"])
        self.assertEqual(before, self.receipt_path().read_bytes())
        self.assertEqual(1, len(self.posts()))

    def test_async_get_cross_binding_or_envelope_is_not_downloaded(self):
        with patch.object(self.project, "resume", return_value={}):
            self.project.submit("image", self.args())
        tid = self.project.data["operations"]["async-001"]["turn_id"]
        final = deepcopy(self.api.finished[tid])
        self.api.finished[tid]["result"]["muse"]["conversation_id"] = "mcv-" + "d" * 48
        self.assertCode("project_result_binding_mismatch", lambda: self.project.resume("async-001"))
        self.api.finished[tid] = final
        self.api.finished[tid]["object"] = "wrong-object"
        self.assertCode("invalid_creation_acknowledgement", lambda: self.project.resume("async-001"))
        self.assertEqual([], p.read_json(self.project.path)["operations"]["async-001"]["outputs"])
        self.assertEqual(1, len(self.posts()))

    def test_malformed_async_ack_rejected_before_accept_or_download(self):
        cid = self.project.data["conversation"]["id"]
        tid = "mtu-" + "b" * 48
        meta = {"conversation_id": cid, "turn_id": tid, "revision": 1,
            "confirmed_revision": 0, "state": "running", "async": True}
        valid = {"id": tid, "object": "muse.turn", "kind": "image", "state": "running", "async": True, "muse": meta}
        self.assertNotIn("data", c.safe_ack("/v1/images/generations", valid))
        changes = [lambda ack: ack.pop("async"), lambda ack: ack.update(async_=True, **{"async": False}),
            lambda ack: ack["muse"].pop("async"), lambda ack: ack["muse"].update(revision=True),
            lambda ack: ack["muse"].update(conversation_id="mcv-invalid"),
            lambda ack: ack.update(id="mtu-" + "c" * 48), lambda ack: ack.update(kind="video"),
            lambda ack: ack.update(state="completed"), lambda ack: ack["muse"].update(**{"async": "true"})]
        for mutate in changes:
            with self.subTest(mutate=changes.index(mutate)):
                ack = deepcopy(valid)
                mutate(ack)
                with self.assertRaises(c.CloudError):
                    c.safe_ack("/v1/images/generations", ack)
        self.assertCode("invalid_creation_acknowledgement", lambda: c.safe_ack("/v1/videos", valid))

    def test_valid_looking_ack_with_wrong_project_revision_or_cid_stops(self):
        with patch.object(self.project, "resume", return_value={}):
            self.project.submit("image", self.args())
        op = self.project.data["operations"]["async-001"]
        for key, value, code in (("revision", 2, "project_result_revision_mismatch"),
                ("conversation_id", "mcv-" + "d" * 48, "project_result_binding_mismatch")):
            ack = deepcopy(op["result"])
            ack["muse"][key] = value
            self.assertCode(code, lambda: self.project.accept(op, ack))

    def test_real_loopback_http_202_precedes_blocked_generation_then_get_only(self):
        self.api.release = threading.Event()
        api = self.api
        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_args):
                pass

            def handle_request(self):
                size = int(self.headers.get("Content-Length", "0"))
                req = Request("http://127.0.0.1" + self.path, data=self.rfile.read(size) if size else None,
                    headers=dict(self.headers), method=self.command)
                try:
                    response = api.open(req)
                    raw = response.read()
                    self.send_response(response.status)
                    for key, value in response.headers.items():
                        self.send_header(key, value)
                except HTTPError as error:
                    raw = error.read()
                    self.send_response(error.code)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            do_GET = do_POST = handle_request
        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        worker = threading.Thread(target=server.serve_forever, daemon=True)
        worker.start()
        try:
            with patch.object(c, "BASE_URL", "http://127.0.0.1:" + str(server.server_port)):
                client = c.Client(key_loader=lambda: "offline-loopback-only", state_dir=self.root / "http-receipts")
                project = p.Project(self.root / "http-project.json", client)
                project.create("loopback")
                binding = {"conversation_id": project.data["conversation"]["id"], "expected_revision": 0}
                value = {"model": "muse-image", "prompt": "offline", "n": 1, "response_format": "url", "async": True}
                started = time.monotonic()
                ack = client.with_options(**binding).create("/v1/images/generations", value, [], "http-001")
                self.assertLess(time.monotonic() - started, 2)
                self.assertEqual("muse.turn", ack["object"])
                self.assertFalse(self.api.release.is_set())
                pending = client.call("GET", "/v1/muse/turns/" + ack["id"])
                self.assertEqual("running", pending["state"])
                self.assertNotIn("result", pending)
                self.api.release.set()
                completed = client.call("GET", "/v1/muse/turns/" + ack["id"])
                result = c.safe_ack("/v1/images/generations", completed["result"])
                self.assertTrue(result["data"])
                same = client.with_options(**binding).create("/v1/images/generations", value, [], "http-001")
                self.assertEqual(ack["id"], same["id"])
                self.assertEqual(1, len(self.posts()))
        finally:
            server.shutdown()
            server.server_close()
            worker.join(timeout=2)


if __name__ == "__main__":
    unittest.main()
