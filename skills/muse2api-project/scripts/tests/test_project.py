import argparse
import base64
from contextlib import redirect_stderr
import hashlib
from io import BytesIO, StringIO
import json
import struct
from pathlib import Path
import sys
import tempfile
import unittest
import zlib
from urllib.error import HTTPError, URLError
from urllib.parse import urlsplit

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import muse_cloud as c
import muse_project as p

PNG = base64.b64decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII=")
MP4 = b"\x00\x00\x00\x18ftypisom" + b"\x00" * 12


class Response(BytesIO):
    def __init__(self, value, kind="application/json"):
        raw = value if isinstance(value, bytes) else c.canonical(value)
        super().__init__(raw)
        self.status = 200
        self.headers = {"Content-Type": kind, "Content-Length": str(len(raw))}


class API:
    def __init__(self):
        self.calls = []
        self.conversations = {}
        self.turns = {}
        self.operations = {}
        self.files = {}
        self.videos = {}
        self.lose_next = False
        self.bad_capabilities = False
        self.unknown_lookup = False
        self.recoveries = 0

    def error(self, req, status=404, code="not_found"):
        raise HTTPError(req.full_url, status, "mock", {}, BytesIO(c.canonical({"error": {"code": code}})))

    def open(self, req, timeout=None):
        method, path = req.method, urlsplit(req.full_url).path
        headers = {k.lower(): v for k, v in req.header_items()}
        self.calls.append((method, path, headers, req.data))
        if path == "/v1/muse/capabilities":
            return Response({"protocol_version": "old" if self.bad_capabilities else p.PROTOCOL,
                "native_conversations": True, "media_operations": True, "operation_lookup": True, "bound_chat": False})
        if path == "/v1/muse/conversations" and method == "POST":
            body = json.loads(req.data)
            key = (body["client_id"], body["client_chat_id"])
            for item in self.conversations.values():
                if item["key"] == key:
                    return Response(item["public"])
            cid = "mcv-" + f"{len(self.conversations)+1:048x}"
            public = {"id": cid, "object": "muse.conversation", "revision": 0, "confirmed_revision": 0,
                "state": "ready", "title": body.get("title", "")}
            self.conversations[cid] = {"key": key, "public": public}
            return Response(public)
        if path.startswith("/v1/muse/conversations/"):
            pieces = path.split("/")
            cid = pieces[4]
            if cid not in self.conversations:
                return self.error(req)
            if path.endswith("/operation"):
                tid = self.operations.get((cid, headers.get("idempotency-key")))
                if not tid or self.unknown_lookup:
                    return self.error(req)
                return Response(self.turns[tid])
            return Response(self.conversations[cid]["public"])
        if path in ("/v1/images/generations", "/v1/images/edits", "/v1/videos") and method == "POST":
            cid = headers.get("x-muse-conversation-id")
            if not cid:
                if path == "/v1/videos":
                    return Response({"id": "video-" + "f" * 48, "object": "video", "status": "queued"})
                return Response({"data": [{"file_id": "file-" + "f" * 48, "url": "/v1/files/file-" + "f" * 48 + "/content"}]})
            if cid not in self.conversations:
                return self.error(req)
            conv = self.conversations[cid]["public"]
            if int(headers["x-muse-expected-revision"]) != conv["revision"]:
                return self.error(req, 409, "upstream_state_unknown")
            rid = headers["idempotency-key"]
            tid = "mtu-" + f"{len(self.turns)+1:048x}"
            rev = conv["revision"] + 1
            meta = {"conversation_id": cid, "turn_id": tid, "revision": rev,
                "confirmed_revision": rev, "state": "completed"}
            if path == "/v1/videos":
                vid = "video-" + f"{len(self.videos)+1:048x}"
                self.videos[vid] = {"id": vid, "object": "video", "status": "completed"}
                result = {"id": vid, "object": "video", "status": "queued", "muse": {**meta, "state": "running", "confirmed_revision": rev-1}}
            else:
                fid = "file-" + f"{len(self.files)+1:048x}"
                self.files[fid] = getattr(self, "image_payload", PNG)
                result = {"data": [{"file_id": fid, "url": "/v1/files/" + fid + "/content",
                    "mime_type": "image/png", "width": 1, "height": 1}], "muse": meta}
            self.turns[tid] = {"id": tid, "object": "muse.turn", **meta, "result": result}
            self.operations[(cid, rid)] = tid
            conv.update(revision=rev, confirmed_revision=rev, state="ready")
            if self.lose_next:
                self.lose_next = False
                raise URLError("simulated response lost")
            return Response(result)
        if path.startswith("/v1/muse/turns/"):
            tid = path.split("/")[4]
            if tid not in self.turns:
                return self.error(req)
            if method == "POST" and path.endswith("/recover"):
                self.recoveries += 1
                return Response({**self.turns[tid]["result"], "muse": {k: self.turns[tid][k] for k in
                    ("conversation_id", "turn_id", "revision", "confirmed_revision", "state")}})
            return Response(self.turns[tid])
        if path.startswith("/v1/files/"):
            fid = path.split("/")[3]
            if fid not in self.files:
                return self.error(req)
            if path.endswith("/content"):
                return Response(self.files[fid], "image/png")
            return Response({"id": fid, "mime_type": "image/png", "bytes": len(self.files[fid])})
        if path.startswith("/v1/videos/"):
            vid = path.split("/")[3]
            if vid not in self.videos:
                return self.error(req)
            return Response(MP4, "video/mp4") if path.endswith("/content") else Response(self.videos[vid])
        return self.error(req)


class Tests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.root = Path(self.temp.name)
        self.api = API()
        self.client = c.Client(key_loader=lambda: "offline-fake-key", opener=self.api, state_dir=self.root / "canonical")
        self.project = p.Project(self.root / "project" / "project.json", self.client)

    def tearDown(self):
        self.temp.cleanup()

    def create(self):
        with self.project.locked():
            return self.project.create("test")

    def args(self, rid="work-001", **kwargs):
        values = dict(prompt="A blue wooden block.", request_id=rid, n=1, reference=None, data_image=None,
            file_id=None, image_url=None, output_dir=None)
        values.update(kwargs)
        return argparse.Namespace(**values)

    def submit(self, kind, args):
        with self.project.locked():
            return self.project.submit(kind, args)

    def media_posts(self):
        return [v for v in self.api.calls if v[0] == "POST" and v[1] in
            ("/v1/images/generations", "/v1/images/edits", "/v1/videos")]

    def assertCode(self, code, fn):
        with self.assertRaises(c.CloudError) as got:
            fn()
        self.assertEqual(code, got.exception.code)

    def test_parser_has_no_state_dir_or_native_sid(self):
        parser = p.build_parser()
        for command in ("create", "open", "status", "resume"):
            self.assertEqual(command, parser.parse_args(["--manifest", "p.json", command]).command)
        with redirect_stderr(StringIO()), self.assertRaises(SystemExit):
            parser.parse_args(["--manifest", "p.json", "--state-dir", "other", "create"])

    def test_old_server_rejected_without_manifest_or_creation(self):
        self.api.bad_capabilities = True
        self.assertCode("native_project_protocol_unavailable", self.create)
        self.assertFalse(self.project.path.exists())
        self.assertFalse(self.media_posts())

    def test_create_is_zero_model_and_idempotent(self):
        first = self.create()
        second = self.create()
        self.assertEqual(first["conversation"]["id"], second["conversation"]["id"])
        self.assertEqual(1, len(self.api.conversations))
        self.assertEqual([], self.media_posts())
        self.assertTrue(self.project.path.exists())
        self.assertNotIn("offline-fake-key", self.project.path.read_text())

    def test_data_image_is_a_local_path_encoded_as_json_with_asset_sha(self):
        self.create()
        path=self.project.path.parent/"reference.png"
        path.write_bytes(PNG)
        result=self.submit("edit",self.args("inline-001",data_image=[str(path)]))
        self.assertEqual("completed",result["operations"][0]["state"])
        posted=json.loads(self.media_posts()[0][3])
        self.assertEqual(["data:image/png;base64,"+base64.b64encode(PNG).decode()],posted["input_reference"])
        assets=p.read_json(self.project.path)["assets"]
        self.assertEqual(str(path.resolve()),assets[0]["source_path"])
        self.assertEqual(hashlib.sha256(PNG).hexdigest(),assets[0]["sha256"])

    def test_same_project_image_edit_video_one_conversation(self):
        self.create()
        first = self.submit("image", self.args())
        fid = first["operations"][0]["result"]["data"][0]["file_id"]
        edit = self.submit("edit", self.args("work-002", file_id=[fid]))
        video = self.submit("video", self.args("work-003", file_id=[fid]))
        self.assertEqual("in_progress", video["operations"][-1]["state"])
        with self.project.locked():
            completed = self.project.resume("work-003")
        self.assertEqual("completed", completed["operations"][-1]["state"])
        self.assertEqual(1, len({x[2]["x-muse-conversation-id"] for x in self.media_posts()}))
        self.assertEqual(["0", "1", "2"], [x[2]["x-muse-expected-revision"] for x in self.media_posts()])
        self.assertEqual(3, len(self.media_posts()))
        self.assertTrue(Path(completed["operations"][-1]["outputs"][0]["output"]).exists())
        data = p.read_json(self.project.path)
        self.assertEqual(hashlib.sha256(PNG).hexdigest(), data["assets"][0]["sha256"])

    def test_restart_same_rid_is_get_only_and_reuses_download(self):
        self.create()
        self.submit("image", self.args())
        self.project = p.Project(self.project.path, self.client)
        self.submit("image", self.args())
        self.assertEqual(1, len(self.media_posts()))

    def test_lost_response_recovers_by_get_lookup_without_post(self):
        self.create()
        self.api.lose_next = True
        self.assertCode("transport_failed", lambda: self.submit("image", self.args()))
        self.project = p.Project(self.project.path, self.client)
        with self.project.locked():
            result = self.project.resume("work-001")
        self.assertEqual("completed", result["operations"][0]["state"])
        self.assertEqual(1, len(self.media_posts()))
        lookup = [v for v in self.api.calls if v[1].endswith("/operation")]
        self.assertEqual("work-001", lookup[0][2]["idempotency-key"])
        self.assertEqual(0, self.api.recoveries)

    def test_unknown_lookup_404_stays_unknown_and_does_not_submit(self):
        self.create()
        self.api.lose_next = True
        self.assertCode("transport_failed", lambda: self.submit("image", self.args()))
        self.api.unknown_lookup = True
        self.assertCode("operation_delivery_unknown_keep_rid", lambda: self.project.resume("work-001"))
        self.assertCode("project_has_unresolved_operation_do_not_create", lambda: self.submit("image", self.args("other")))
        self.assertEqual(1, len(self.media_posts()))

    def test_same_rid_changed_input_rejected_before_post(self):
        self.create()
        self.submit("image", self.args())
        self.assertCode("project_request_id_input_changed", lambda: self.submit("image", self.args(prompt="Different")))
        self.assertEqual(1, len(self.media_posts()))

    def test_two_projects_same_key_are_independent_and_share_ledger_root(self):
        self.create()
        self.submit("image", self.args("project-a-001"))
        other = p.Project(self.root / "another" / "project.json", self.client)
        with other.locked():
            other.create()
            other.submit("image", self.args("project-b-001"))
        self.assertNotEqual(self.project.data["conversation"]["id"], other.data["conversation"]["id"])
        self.assertEqual(2, len(list((self.client.state_dir / self.client.scope).glob("*.json"))))
        self.assertEqual(2, len(self.media_posts()))

    def test_wrong_key_stops_before_network(self):
        self.create()
        before = len(self.api.calls)
        wrong = c.Client(key_loader=lambda: "other-fake-key", opener=self.api, state_dir=self.client.state_dir)
        project = p.Project(self.project.path, wrong)
        self.assertCode("project_key_scope_mismatch", project.open)
        self.assertCode("project_key_scope_mismatch", project.create)
        self.assertEqual(before, len(self.api.calls))

    def test_local_lock_blocks_second_writer(self):
        with self.project.locked():
            other = p.Project(self.project.path, self.client)
            with self.assertRaises(c.CloudError) as got:
                with other.locked():
                    pass
            self.assertEqual("project_locked_review_stale_lock", got.exception.code)

    def test_explicit_recover_only_and_original_turn(self):
        self.create()
        self.submit("video", self.args())
        with self.project.locked():
            self.project.resume("work-001", recover=True)
        self.assertEqual(1, self.api.recoveries)
        self.assertEqual(1, len(self.media_posts()))
        posts = [x[1] for x in self.api.calls if x[0] == "POST"]
        self.assertEqual(1, len([x for x in posts if x.endswith("/recover")]))

    def test_edit_requires_reference_and_nonimage_stops_locally(self):
        self.create()
        self.assertCode("edit_requires_image_reference", lambda: self.submit("edit", self.args()))
        pdf = self.root / "not-image.pdf"
        pdf.write_bytes(b"%PDF-1.4")
        with self.assertRaises(c.CloudError):
            self.submit("edit", self.args(reference=[str(pdf)]))
        self.assertFalse(self.media_posts())

    def test_file_content_change_is_not_silently_reused(self):
        self.create()
        src = self.root / "ref.png"
        src.write_bytes(PNG)
        self.submit("edit", self.args(reference=[str(src)]))
        src.write_bytes(PNG + b"change")
        self.assertCode("project_request_id_input_changed", lambda: self.submit("edit", self.args(reference=[str(src)])))
        self.assertEqual(1, len(self.media_posts()))

    def test_legacy_ledger_unchanged_and_not_migrated_to_bound(self):
        value = {"model": "muse-video", "prompt": "legacy"}
        first = self.client.create("/v1/videos", value, [], "legacy-001")
        self.assertEqual(first, self.client.create("/v1/videos", value, [], "legacy-001"))
        path = self.client.state_dir / self.client.scope / (p.digest(b"legacy-001") + ".json")
        original = path.read_bytes()
        bound = self.client.with_options(conversation_id="mcv-" + "a"*48, expected_revision=0)
        self.assertCode("legacy_receipt_not_bound_to_conversation",
            lambda: bound.create("/v1/videos", value, [], "legacy-001"))
        self.assertEqual(original, path.read_bytes())
        self.assertEqual(1, len(self.media_posts()))

    def test_binding_and_revision_participate_in_fingerprint(self):
        self.create()
        self.submit("image", self.args())
        op = p.read_json(self.project.path)["operations"]["work-001"]
        value = {"model": "muse-image", "prompt": self.args().prompt, "n": 1, "response_format": "url"}
        for binding in ({"conversation_id": "mcv-"+"f"*48, "expected_revision": 0},
                        {"conversation_id": op["binding"]["conversation_id"], "expected_revision": 9}):
            self.assertCode("request_id_conflicts_with_saved_input",
                lambda binding=binding: self.client.with_options(**binding).create("/v1/images/generations", value, [], "work-001"))
        self.assertEqual(1, len(self.media_posts()))

    def test_no_arbitrary_headers_and_original_client_is_unbound(self):
        with self.assertRaises(TypeError):
            self.client.with_options(Authorization="replacement")
        self.assertCode("invalid_expected_revision",
            lambda: self.client.with_options(conversation_id="mcv-"+"a"*48, expected_revision=True))
        self.assertIsNone(self.client._binding)

    def test_missing_receipt_does_not_authorize_repost(self):
        self.create()
        self.api.lose_next = True
        self.assertCode("transport_failed", lambda: self.submit("image", self.args()))
        for file in (self.client.state_dir / self.client.scope).glob("*.json"):
            file.unlink()
        with self.project.locked():
            self.project.resume("work-001")
        self.assertEqual(1, len(self.media_posts()))
        restored = list((self.client.state_dir / self.client.scope).glob("*.json"))
        self.assertEqual(1, len(restored))
        self.assertTrue(p.read_json(restored[0])["restored_by_readonly_operation_lookup"])

    def test_old_server_missing_capability_endpoint_stops_creation(self):
        original = self.api.open
        def without_capabilities(req, timeout=None):
            if urlsplit(req.full_url).path == "/v1/muse/capabilities":
                return self.api.error(req)
            return original(req, timeout)
        self.api.open = without_capabilities
        self.assertCode("native_project_protocol_unavailable", self.create)
        self.assertFalse(self.project.path.exists())

    def test_http_error_retains_safe_turn_and_never_replays(self):
        self.create()
        original = self.api.open
        def fail_after_accept(req, timeout=None):
            response = original(req, timeout)
            if req.method == "POST" and urlsplit(req.full_url).path == "/v1/images/generations":
                result = json.loads(response.getvalue())
                raw = {"error": {"code": "creative_operation_unknown"}, "muse": result["muse"]}
                raise HTTPError(req.full_url, 409, "mock", {}, BytesIO(c.canonical(raw)))
            return response
        self.api.open = fail_after_accept
        self.assertCode("creative_operation_unknown", lambda: self.submit("image", self.args()))
        self.project = p.Project(self.project.path, self.client)
        with self.project.locked():
            result = self.project.resume("work-001")
        self.assertEqual("completed", result["operations"][0]["state"])
        self.assertEqual(1, len(self.media_posts()))

    def test_media_type_mismatch_keeps_alternate_file_without_success(self):
        self.create()
        file_id = "file-" + "ab" * 24
        turn_id = "mtu-" + "1" * 48
        with self.project.locked():
            self.project.open()
            conversation = self.project.data["conversation"]["id"]
            self.project.data["operations"]["work-001"] = {
                "request_id": "work-001", "kind": "image", "path": "/v1/images/generations",
                "binding": {"conversation_id": conversation, "expected_revision": 0},
                "input_sha256": "ab" * 32, "created_at": "2026-12-01T00:00:00Z",
                "delivery_mode": "async", "state": "in_progress", "turn_id": turn_id, "outputs": [],
                "input": {"assets": []},
            }
            self.project.save()
            self.api.turns[turn_id] = {
                "id": turn_id, "object": "muse.turn", "kind": "image", "async": True, "state": "failed",
                "error": {"code": "media_type_mismatch", "message": "secret prompt /tmp/secret.mp4"},
                "observed_media": [
                    {"file_id": file_id, "kind": "video", "mime": "video/mp4",
                        "url": "/v1/files/" + file_id + "/content", "filename": "/tmp/secret.mp4"},
                    {"file_id": "not-a-file", "kind": "video", "mime": "video/mp4", "url": "/tmp/secret.mp4"},
                ],
                "muse": {"conversation_id": conversation, "turn_id": turn_id, "revision": 1,
                    "confirmed_revision": 1, "state": "failed", "async": True},
            }
            result = self.project.resume("work-001")
        operation = result["operations"][0]
        self.assertEqual("failed", operation["state"])
        self.assertEqual("media_type_mismatch", operation["error"])
        self.assertEqual([{"file_id": file_id, "kind": "video", "mime": "video/mp4", "url": "/v1/files/" + file_id + "/content"}], operation["observed_media"])
        self.assertNotIn("secret", json.dumps(operation))
        self.assertNotIn("result", operation)
        self.assertEqual([], operation["outputs"])
        self.assertEqual(0, len(self.media_posts()))

    def test_failed_turn_with_error_is_a_queryable_task(self):
        self.create()
        self.submit("video", self.args())
        turn = next(iter(self.api.turns.values()))
        turn["state"] = "failed"
        turn["error"] = {"code": "upstream_refusal"}
        with self.project.locked():
            result = self.project.resume("work-001")
        self.assertEqual("failed", result["operations"][0]["state"])
        self.assertEqual("upstream_refusal", result["operations"][0]["error"])
        self.assertEqual(1, len(self.media_posts()))

    def test_old_operation_resume_does_not_rewind_project_revision(self):
        self.create()
        self.submit("image", self.args("first"))
        self.submit("image", self.args("second"))
        with self.project.locked():
            result = self.project.resume("first")
        self.assertEqual(2, result["conversation"]["confirmed_revision"])
        self.assertEqual(2, len(self.media_posts()))

    def test_unknown_turn_from_another_conversation_is_rejected(self):
        self.create()
        self.api.lose_next = True
        self.assertCode("transport_failed", lambda: self.submit("image", self.args()))
        next(iter(self.api.turns.values()))["conversation_id"] = "mcv-" + "f"*48
        self.assertCode("operation_lookup_binding_mismatch", lambda: self.project.resume("work-001"))
        self.assertEqual(1, len(self.media_posts()))

    def test_cached_asset_tampering_stops_before_edit(self):
        self.create()
        result = self.submit("image", self.args())
        op = result["operations"][0]
        Path(op["outputs"][0]["output"]).write_bytes(PNG + b"tampered")
        fid = op["result"]["data"][0]["file_id"]
        self.assertCode("project_asset_missing_or_changed", lambda: self.submit("edit", self.args("edit", file_id=[fid])))
        self.assertEqual(1, len(self.media_posts()))

    def test_asset_parent_is_registered(self):
        self.create()
        first = self.submit("image", self.args())
        fid = first["operations"][0]["result"]["data"][0]["file_id"]
        self.submit("edit", self.args("edit", file_id=[fid]))
        data = p.read_json(self.project.path)
        edited = data["operations"]["edit"]
        child = next(a for a in data["assets"] if a.get("file_id") == edited["result"]["data"][0]["file_id"])
        self.assertEqual([data["operations"]["edit"]["input"]["assets"][0]["asset_id"]], child["parents"])

    def test_bound_resource_gets_always_include_conversation(self):
        self.create()
        fid = "file-" + "e"*48
        self.api.files[fid] = PNG
        self.submit("edit", self.args("external-asset", file_id=[fid]))
        self.submit("video", self.args("video", file_id=[fid]))
        with self.project.locked():
            self.project.resume("video")
        resources = [v for v in self.api.calls if v[0] == "GET" and
            (v[1].startswith("/v1/files/") or v[1].startswith("/v1/videos/"))]
        self.assertGreaterEqual(len(resources), 5)
        cid = self.project.data["conversation"]["id"]
        for _, _, headers, _ in resources:
            self.assertEqual(cid, headers["x-muse-conversation-id"])
            self.assertIn("x-muse-expected-revision", headers)

    def test_large_generated_png_downloads_but_cannot_be_reference(self):
        def chunk(tag, data):
            return struct.pack(">I", len(data)) + tag + data + struct.pack(">I", zlib.crc32(tag + data))
        data = b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", 1, 1, 8, 2, 0, 0, 0))
        data += chunk(b"npAD", b"\0" * c.MAX_IMAGE) + chunk(b"IDAT", zlib.compress(b"\0\x05\x10\x20")) + chunk(b"IEND", b"")
        self.assertGreater(len(data), c.MAX_IMAGE)
        self.api.image_payload = data
        self.create()
        result = self.submit("image", self.args())
        op = result["operations"][0]
        output = op["outputs"][0]
        self.assertEqual("completed", op["state"])
        self.assertTrue(output["container_verified"])
        self.assertFalse(output["reference_eligible"])
        self.assertEqual(hashlib.sha256(data).hexdigest(), output["sha256"])
        self.assertEqual(data, Path(output["output"]).read_bytes())
        with self.project.locked():
            self.project.resume("work-001")
        fid = op["result"]["data"][0]["file_id"]
        self.assertCode("reference_image_size_limit", lambda: self.submit("edit", self.args("edit", file_id=[fid])))
        self.assertCode("reference_image_size_limit", lambda: self.submit("edit", self.args("edit-local", reference=[output["output"]])))
        self.assertEqual(1, len(self.media_posts()))

    def test_generated_image_mime_mismatch_is_rejected(self):
        path = self.root / "output.png"
        path.write_bytes(PNG)
        self.assertCode("generated_image_mime_mismatch", lambda: p.downloaded_image_mime(path, "image/jpeg"))


if __name__ == "__main__":
    unittest.main()
