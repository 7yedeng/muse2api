#!/usr/bin/env python3
"""Candidate Muse project runner. No production capability is assumed."""
from __future__ import annotations

import argparse
from contextlib import contextmanager
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import re
import sys
import time
import uuid

import muse_cloud as cloud

PROTOCOL = "muse-creative-v1"
SCHEMA = "muse-creative-project/v1"
CID = re.compile(r"mcv-[0-9a-f]{48}\Z")
TID = re.compile(r"mtu-[0-9a-f]{48}\Z")
BLOCKING = {"reserved", "submission_pending", "unknown", "running", "in_progress", "acknowledged", "needs_reconciliation"}


def now():
    return datetime.now(timezone.utc).isoformat()


def digest(data):
    return hashlib.sha256(data).hexdigest()


def downloaded_image_mime(path, declared=None):
    path = Path(path)
    size = path.stat().st_size
    if not 0 < size <= cloud.MAX_DOWNLOAD:
        raise cloud.CloudError("generated_image_size_limit")
    with path.open("rb") as inp:
        header = inp.read(12)
    if header.startswith(b"\x89PNG\r\n\x1a\n"):
        actual = "image/png"
    elif header.startswith(b"\xff\xd8\xff"):
        actual = "image/jpeg"
    elif header.startswith((b"GIF87a", b"GIF89a")):
        actual = "image/gif"
    elif header.startswith(b"RIFF") and header[8:12] == b"WEBP":
        actual = "image/webp"
    else:
        raise cloud.CloudError("generated_image_container_invalid")
    if declared not in (None, "application/octet-stream", actual):
        raise cloud.CloudError("generated_image_mime_mismatch")
    return actual


def read_json(path):
    try:
        value = json.loads(path.read_text(encoding="utf-8"))
        if not isinstance(value, dict):
            raise ValueError
        return value
    except (OSError, ValueError):
        raise cloud.CloudError("project_state_unreadable_do_not_resubmit") from None


def atomic_json(path, value, *, exclusive=False):
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    if path.is_symlink():
        raise cloud.CloudError("project_symlink_not_allowed")
    temp = path if exclusive else path.with_name(path.name + ".tmp-" + uuid.uuid4().hex)
    fd = os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as out:
        json.dump(value, out, ensure_ascii=False, indent=2)
        out.flush()
        os.fsync(out.fileno())
    if not exclusive:
        os.replace(temp, path)


class Project:
    def __init__(self, manifest, client):
        supplied = Path(manifest).expanduser()
        if supplied.is_symlink():
            raise cloud.CloudError("project_symlink_not_allowed")
        self.path = supplied.resolve()
        self.client = client
        self.data = None
        self._capabilities = None

    @contextmanager
    def locked(self):
        self.path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
        lock = self.path.with_name(self.path.name + ".lock")
        token = uuid.uuid4().hex
        try:
            atomic_json(lock, {"token": token, "created_at": now(), "pid": os.getpid()}, exclusive=True)
        except FileExistsError:
            raise cloud.CloudError("project_locked_review_stale_lock") from None
        try:
            yield
        finally:
            if lock.exists() and read_json(lock).get("token") == token:
                lock.unlink()

    def capabilities(self):
        try:
            value = self.client.call("GET", "/v1/muse/capabilities")
        except cloud.CloudError as exc:
            if exc.status in (404, 405):
                raise cloud.CloudError("native_project_protocol_unavailable", status=exc.status) from None
            raise
        if (value.get("protocol_version") != PROTOCOL or value.get("native_conversations") is not True
                or value.get("media_operations") is not True or value.get("operation_lookup") is not True):
            raise cloud.CloudError("native_project_protocol_unavailable")
        self._capabilities = value
        return value

    def load(self):
        self.data = read_json(self.path)
        if self.data.get("schema") != SCHEMA or self.data.get("origin") != cloud.BASE_URL:
            raise cloud.CloudError("project_schema_or_origin_mismatch")
        if self.data.get("scope_sha256") != self.client.scope:
            raise cloud.CloudError("project_key_scope_mismatch")
        if not isinstance(self.data.get("operations"), dict) or not isinstance(self.data.get("assets"), list):
            raise cloud.CloudError("invalid_project_manifest")
        return self.data

    def save(self):
        self.data["updated_at"] = now()
        self.data["manifest_revision"] = self.data.get("manifest_revision", 0) + 1
        atomic_json(self.path, self.data)

    def conversation(self, value):
        if not isinstance(value, dict) or not CID.fullmatch(str(value.get("id", ""))):
            raise cloud.CloudError("invalid_conversation_acknowledgement", unknown=True)
        if value.get("object") != "muse.conversation":
            raise cloud.CloudError("invalid_conversation_acknowledgement", unknown=True)
        for key in ("revision", "confirmed_revision"):
            if type(value.get(key)) is not int or value[key] < 0:
                raise cloud.CloudError("invalid_conversation_acknowledgement", unknown=True)
        if value["confirmed_revision"] > value["revision"]:
            raise cloud.CloudError("invalid_conversation_acknowledgement", unknown=True)
        old = self.data.get("conversation", {}).get("id")
        if old and old != value["id"]:
            raise cloud.CloudError("project_conversation_changed", unknown=True)
        self.data["conversation"] = {key: value[key] for key in ("id", "revision", "confirmed_revision", "state") if key in value}
        self.save()

    def create(self, title=None, client_id=None):
        if self.path.exists():
            self.load()
            if title is not None and title != self.data.get("title"):
                raise cloud.CloudError("project_create_input_changed")
            if client_id is not None and client_id != self.data.get("client_id"):
                raise cloud.CloudError("project_create_input_changed")
            self.capabilities()
            if self.data.get("conversation", {}).get("id"):
                return self.open(check_capabilities=False)
        else:
            self.capabilities()
            project_id = uuid.uuid4().hex
            self.data = {"schema": SCHEMA, "origin": cloud.BASE_URL, "scope_sha256": self.client.scope,
                "project_id": project_id, "branch_id": uuid.uuid4().hex,
                "client_id": client_id or "muse-project-cli-v1", "client_chat_id": project_id,
                "create_request_id": "project-" + project_id + "-create", "title": title or "",
                "conversation": {"state": "binding_pending"}, "operations": {}, "assets": [],
                "created_at": now(), "manifest_revision": 0}
            atomic_json(self.path, self.data, exclusive=True)
        payload = {"client_id": self.data["client_id"], "client_chat_id": self.data["client_chat_id"],
            "mode": "native", "input_mode": "delta"}
        if self.data.get("title"):
            payload["title"] = self.data["title"]
        value = self.client.request("POST", "/v1/muse/conversations", cloud.canonical(payload),
            "application/json", self.data["create_request_id"])
        self.conversation(value)
        return self.summary()

    def open(self, *, check_capabilities=True):
        self.load()
        if check_capabilities:
            self.capabilities()
        cid = self.data.get("conversation", {}).get("id")
        if not CID.fullmatch(str(cid or "")):
            raise cloud.CloudError("project_binding_pending_use_create_same_manifest")
        self.conversation(self.client.call("GET", "/v1/muse/conversations/" + cid))
        return self.summary()

    def summary(self):
        return {"manifest": str(self.path), "project_id": self.data["project_id"],
            "branch_id": self.data["branch_id"], "conversation": self.data["conversation"],
            "operations": [{key: op[key] for key in
                ("request_id", "kind", "delivery_mode", "state", "turn_id", "video_id", "result", "outputs", "error", "dispatch_state", "billing_task_id", "billing", "resolution")
                if key in op} for op in self.data["operations"].values()]}

    def receipt(self, op):
        path = self.client.state_dir / self.client.scope / (digest(op["request_id"].encode()) + ".json")
        if not path.exists():
            return None
        value = read_json(path)
        if (value.get("scope_sha256") != self.client.scope or value.get("fingerprint_version") != 2
                or value.get("binding") != op["binding"] or value.get("input_sha256") != op["input_sha256"]):
            raise cloud.CloudError("project_receipt_binding_mismatch", unknown=True)
        return value

    def restore_missing_receipt(self, op, meta, result):
        if self.receipt(op) is not None:
            return
        record = {"request_id": op["request_id"], "base_url": cloud.BASE_URL, "path": op["path"],
            "scope_sha256": self.client.scope, "input_sha256": op["input_sha256"], "fingerprint_version": 2,
            "binding": op["binding"], "state": "delivery_unknown_or_rejected", "muse": meta,
            "created_at": op["created_at"], "restored_by_readonly_operation_lookup": True}
        if isinstance(result, dict) and (result.get("data") or str(result.get("id", "")).startswith("video-")):
            ack = cloud.safe_ack(op["path"], {**result, "muse": meta})
            record.update(state="acknowledged", result=ack, resource_id=ack.get("id"))
        target = self.client.state_dir / self.client.scope / (digest(op["request_id"].encode()) + ".json")
        try:
            atomic_json(target, record, exclusive=True)
        except FileExistsError:
            self.receipt(op)

    def not_dispatched_receipt(self, op, receipt):
        if ("resolution" in op or receipt and receipt.get("state") == "not_dispatched") and op["binding"]["conversation_id"] != self.data["conversation"].get("id"):
            raise cloud.CloudError("project_dispatch_proof_mismatch_keep_rid", unknown=True)
        if "resolution" in op:
            resolution = op["resolution"]
            path = "/v1/muse/conversations/" + op["binding"]["conversation_id"] + "/operation"
            proof = cloud.safe_operation_resolution(resolution.get("proof") if isinstance(resolution, dict) else None,
                origin=cloud.BASE_URL, scope=self.client.scope, lookup_path=path,
                request_id=op["request_id"], binding=op["binding"])
            receipt_path = self.client.state_dir / self.client.scope / (digest(op["request_id"].encode()) + ".json")
            if (proof is None or not receipt or receipt.get("state") not in ("submission_pending", "delivery_unknown_or_rejected")
                    or resolution.get("state") != "not_dispatched" or resolution.get("input_sha256") != op["input_sha256"]
                    or resolution.get("canonical_receipt_sha256") != digest(receipt_path.read_bytes())
                    or (op.get("billing_task_id") is not None and op["billing_task_id"] != proof["billing_task_id"])
                    or (isinstance(receipt.get("billing"), dict) and receipt["billing"].get("request_id") is not None
                        and receipt["billing"]["request_id"] != proof["billing_task_id"])
                    or any(key in op for key in ("turn_id", "video_id", "result"))
                    or any(key in receipt for key in ("muse", "resource_id", "result"))):
                raise cloud.CloudError("project_lookup_resolution_mismatch_keep_rid", unknown=True)
            return proof
        if not receipt or receipt.get("state") != "not_dispatched":
            return None
        proof = cloud.safe_dispatch_proof(receipt.get("dispatch_proof"), origin=cloud.BASE_URL,
            scope=self.client.scope, path=op["path"], request_id=op["request_id"],
            binding=op["binding"], input_sha256=op["input_sha256"])
        if (proof is None or receipt.get("base_url") != cloud.BASE_URL
                or receipt.get("request_id") != op["request_id"] or receipt.get("path") != op["path"]
                or any(key in op for key in ("turn_id", "video_id", "result"))
                or any(key in receipt for key in ("muse", "resource_id", "result"))):
            raise cloud.CloudError("project_dispatch_proof_mismatch_keep_rid", unknown=True)
        return proof

    def accept_not_dispatched(self, op, proof):
        op.update(state="not_dispatched", dispatch_state="not_dispatched",
            billing_task_id=proof["billing_task_id"])
        self.save()

    def accept(self, op, result):
        ack = cloud.safe_ack(op["path"], result)
        meta = ack.get("muse")
        if not meta or meta["conversation_id"] != self.data["conversation"]["id"]:
            raise cloud.CloudError("project_result_binding_mismatch", unknown=True)
        if meta["revision"] < op["binding"]["expected_revision"]:
            raise cloud.CloudError("project_result_revision_mismatch", unknown=True)
        async_image = op["kind"] != "video" and op.get("delivery_mode", "sync") == "async"
        if op["kind"] != "video" and (meta.get("async") is True) != async_image:
            raise cloud.CloudError("project_result_delivery_mode_mismatch", unknown=True)
        if async_image and meta["revision"] != op["binding"]["expected_revision"] + 1:
            raise cloud.CloudError("project_result_revision_mismatch", unknown=True)
        if op.get("turn_id") and op["turn_id"] != meta["turn_id"]:
            raise cloud.CloudError("project_turn_changed", unknown=True)
        if ack.get("object") == "muse.turn":
            if not (op.get("state") == "completed" and op.get("result", {}).get("data")):
                op.update(result=ack, turn_id=meta["turn_id"],
                    state=meta["state"] if meta["state"] in ("failed", "unknown") else "in_progress")
                self.merge_meta(meta)
                self.save()
            return
        op.update(result=ack, turn_id=meta["turn_id"])
        if op["kind"] == "video":
            op["video_id"] = ack["id"]
            op["state"] = "completed" if ack.get("status") == "completed" and meta["state"] == "completed" else "in_progress"
        else:
            op["state"] = "completed" if meta["state"] == "completed" else "acknowledged"
        self.merge_meta(meta)
        self.save()

    def merge_meta(self, meta):
        current = self.data["conversation"]
        if (meta["revision"] > current["revision"] or meta["revision"] == current["revision"]
                and meta["confirmed_revision"] >= current["confirmed_revision"]):
            current.update(revision=meta["revision"], confirmed_revision=meta["confirmed_revision"], state=meta["state"])

    def asset_descriptors(self, args):
        assets = []
        conv = self.data["conversation"]
        bound = self.client.with_options(conversation_id=conv["id"], expected_revision=conv["confirmed_revision"])
        for name in ("reference", "data_image"):
            for raw in getattr(args, name, None) or []:
                path = Path(raw).expanduser().resolve()
                data, mime, filename = cloud.image_bytes(path)
                item = {"asset_id": "asset-" + digest(data)[:32], "kind": name, "source_path": str(path), "sha256": digest(data),
                    "mime_type": mime, "filename": filename, "parents": []}
                assets.append(item)
                if not any(a.get("asset_id") == item["asset_id"] for a in self.data["assets"]):
                    self.data["assets"].append(item)
        for fid in getattr(args, "file_id", None) or []:
            if not re.fullmatch(r"file-[0-9a-f]{48}", fid):
                raise cloud.CloudError("invalid_image_reference")
            known = next((a for a in self.data["assets"] if a.get("file_id") == fid and a.get("sha256")), None)
            if known:
                cached = Path(known.get("source_path") or known.get("output", ""))
                if not cached.is_file() or digest(cached.read_bytes()) != known["sha256"]:
                    raise cloud.CloudError("project_asset_missing_or_changed")
                cloud.image_bytes(cached)
                assets.append(dict(known))
                continue
            meta = bound.call("GET", "/v1/files/" + fid)
            mime = meta.get("mime_type") or meta.get("mime")
            if not isinstance(mime, str) or not mime.startswith("image/"):
                raise cloud.CloudError("project_reference_must_be_image")
            target = self.path.parent / "assets" / (fid + ".img")
            if target.exists():
                raise cloud.CloudError("unregistered_asset_exists_review_before_reuse")
            downloaded = bound.download("/v1/files/" + fid + "/content", target)
            actual = downloaded_image_mime(target, downloaded.get("mime_type"))
            item = {"asset_id": "asset-" + downloaded["sha256"][:32], "kind": "file_id", "file_id": fid, "sha256": downloaded["sha256"],
                "mime_type": actual, "source_path": downloaded["output"], "parents": []}
            self.data["assets"].append(item)
            self.save()
            cloud.image_bytes(target)
            assets.append(dict(item))
        for url in getattr(args, "image_url", None) or []:
            cloud.reference(url)
            assets.append({"kind": "public_https", "source_sha256": digest(url.encode()),
                "content_sha256": None})
        return assets

    def submit(self, kind, args):
        self.open()
        rid = args.request_id
        if not cloud.REQUEST_RE.fullmatch(rid):
            raise cloud.CloudError("invalid_request_id")
        refs, files = cloud.collect_refs(args)
        if kind == "edit" and not (refs or files):
            raise cloud.CloudError("edit_requires_image_reference")
        if kind == "image" and (refs or files):
            raise cloud.CloudError("use_edit_for_image_references")
        model = "muse-video" if kind == "video" else "muse-image"
        previous = self.data["operations"].get(rid)
        # The original wire mode is part of the intent. A capability upgrade
        # must never change the body or fingerprint of an existing request ID.
        delivery_mode = None
        if kind != "video":
            delivery_mode = previous.get("delivery_mode", "sync") if previous else (
                "async" if (self._capabilities or {}).get("async_images") is True else "sync")
            if delivery_mode not in ("sync", "async"):
                raise cloud.CloudError("project_invalid_delivery_mode")
        value = {"model": model, "prompt": args.prompt}
        if refs:
            value["input_reference"] = refs
        if kind != "video":
            value.update(n=args.n, response_format="url")
            if delivery_mode == "async":
                value["async"] = True
        path = "/v1/videos" if kind == "video" else "/v1/images/edits" if kind == "edit" else "/v1/images/generations"
        body = cloud.multipart(value, files, rid)[0] if files else cloud.canonical(value)
        intent_sha = digest(path.encode() + b"\0" + body)
        if previous:
            if previous["intent_sha256"] != intent_sha or previous["kind"] != kind:
                raise cloud.CloudError("project_request_id_input_changed")
            return self.resume(request_id=rid, output_dir=getattr(args, "output_dir", None), check_capabilities=False)
        for old in self.data["operations"].values():
            if old.get("state") == "not_dispatched" and self.not_dispatched_receipt(old, self.receipt(old)) is None:
                raise cloud.CloudError("project_dispatch_proof_unavailable_keep_rid", unknown=True)
        if any(op.get("state") in BLOCKING for op in self.data["operations"].values()):
            raise cloud.CloudError("project_has_unresolved_operation_do_not_create")
        conv = self.data["conversation"]
        if conv["revision"] != conv["confirmed_revision"]:
            raise cloud.CloudError("project_conversation_not_settled")
        assets = self.asset_descriptors(args)
        binding = {"conversation_id": conv["id"], "expected_revision": conv["confirmed_revision"]}
        fingerprint = digest(cloud.canonical({"version": 2, "path": path, "body_sha256": digest(body), **binding}))
        output_dir = Path(args.output_dir).expanduser().resolve() if args.output_dir else self.path.parent / "outputs" / rid
        op = {"request_id": rid, "kind": kind, "path": path, "binding": binding,
            "intent_sha256": intent_sha, "input_sha256": fingerprint, "state": "reserved", "created_at": now(),
            "input": {"model": model, "prompt": args.prompt, "n": getattr(args, "n", 1), "assets": assets},
            "canonical_receipt": {"scope_sha256": self.client.scope, "request_id_sha256": digest(rid.encode())},
            "output_dir": str(output_dir), "outputs": []}
        if delivery_mode is not None:
            op["delivery_mode"] = delivery_mode
        self.data["operations"][rid] = op
        self.save()
        try:
            result = self.client.with_options(**binding).create(path, value, files, rid)
            self.accept(op, result)
        except BaseException as exc:
            op["state"] = "unknown"
            if isinstance(exc, cloud.CloudError):
                op["error"] = exc.code
                if exc.muse and exc.muse["conversation_id"] == conv["id"]:
                    op["turn_id"] = exc.muse["turn_id"]
                if exc.billing is not None:
                    op["billing"] = exc.billing
                if exc.dispatch_proof is not None:
                    proof = self.not_dispatched_receipt(op, self.receipt(op))
                    if proof is not None:
                        op.update(state="not_dispatched", dispatch_state="not_dispatched", billing_task_id=proof["billing_task_id"])
            self.save()
            raise
        if op["state"] == "completed":
            self.download(op)
        elif delivery_mode == "async":
            return self.resume(request_id=rid, wait=True, timeout=900, check_capabilities=False)
        return self.summary()

    def turn_meta(self, value, op):
        raw = value.get("muse")
        if raw is None:
            raw = {key: value[key] for key in ("conversation_id", "revision", "confirmed_revision", "state", "async") if key in value}
            raw["turn_id"] = value.get("id")
        meta = cloud.safe_muse_meta(raw)
        if meta["conversation_id"] != self.data["conversation"]["id"] or meta["turn_id"] != op["turn_id"]:
            raise cloud.CloudError("project_turn_binding_mismatch", unknown=True)
        if op["kind"] != "video" and op.get("delivery_mode", "sync") == "async":
            if meta.get("async") is not True or meta["revision"] != op["binding"]["expected_revision"] + 1:
                raise cloud.CloudError("project_turn_binding_mismatch", unknown=True)
            cloud.safe_ack(op["path"], value)
        return meta

    def resume(self, request_id=None, *, recover=False, wait=False, timeout=900, output_dir=None, check_capabilities=True):
        self.load()
        if request_id:
            op = self.data["operations"].get(request_id)
            if not op:
                raise cloud.CloudError("project_operation_not_found")
        else:
            pending = [o for o in self.data["operations"].values() if o.get("state") in BLOCKING]
            if len(pending) != 1:
                raise cloud.CloudError("select_exact_project_request_id")
            op = pending[0]
        receipt = self.receipt(op)
        proof = self.not_dispatched_receipt(op, receipt)
        if proof is not None:
            if op.get("state") != "not_dispatched":
                self.accept_not_dispatched(op, proof)
            return self.summary()
        if op.get("state") == "not_dispatched":
            raise cloud.CloudError("project_dispatch_proof_unavailable_keep_rid", unknown=True)
        if check_capabilities:
            self.capabilities()
        if output_dir is not None:
            op["output_dir"] = str(Path(output_dir).expanduser().resolve())
            self.save()
        if receipt and receipt.get("state") == "acknowledged":
            self.accept(op, receipt["result"])
        elif receipt and isinstance(receipt.get("muse"), dict):
            meta = cloud.safe_muse_meta(receipt["muse"])
            if meta["conversation_id"] == self.data["conversation"]["id"]:
                op["turn_id"] = meta["turn_id"]
        if not op.get("turn_id"):
            try:
                found = self.client.with_options(**op["binding"]).request("GET", "/v1/muse/conversations/" + self.data["conversation"]["id"]
                    + "/operation", request_id=op["request_id"])
            except cloud.CloudError as exc:
                if exc.status != 404:
                    exc.unknown = True
                    raise
                op["state"] = "needs_reconciliation"
                self.save()
                raise cloud.CloudError("operation_delivery_unknown_keep_rid", unknown=True) from None
            resolution = getattr(found, "dispatch_resolution", None)
            if resolution is not None:
                path = "/v1/muse/conversations/" + op["binding"]["conversation_id"] + "/operation"
                proof = cloud.safe_operation_resolution(resolution, origin=cloud.BASE_URL, scope=self.client.scope,
                    lookup_path=path, request_id=op["request_id"], binding=op["binding"])
                if proof is None or not receipt:
                    raise cloud.CloudError("project_lookup_resolution_mismatch_keep_rid", unknown=True)
                receipt_path = self.client.state_dir / self.client.scope / (digest(op["request_id"].encode()) + ".json")
                op["resolution"] = {"state": "not_dispatched", "input_sha256": op["input_sha256"],
                    "canonical_receipt_sha256": digest(receipt_path.read_bytes()), "proof": proof}
                self.not_dispatched_receipt(op, receipt)
                self.accept_not_dispatched(op, proof)
                return self.summary()
            candidate = found.get("muse", found)
            candidate_id = candidate.get("turn_id") or found.get("id")
            if not TID.fullmatch(str(candidate_id or "")) or candidate.get("conversation_id") != self.data["conversation"]["id"]:
                raise cloud.CloudError("operation_lookup_binding_mismatch", unknown=True)
            op["turn_id"] = candidate_id
            self.turn_meta(found, op)
            self.save()
        deadline = time.monotonic() + timeout
        recover_once = recover
        while True:
            if recover_once:
                op["recovery_requested_at"] = now()
                self.save()
                value = self.client.request("POST", "/v1/muse/turns/" + op["turn_id"] + "/recover",
                    cloud.canonical({}), "application/json", op["request_id"])
                recover_once = False
            else:
                value = self.client.call("GET", "/v1/muse/turns/" + op["turn_id"])
            meta = self.turn_meta(value, op)
            result = value.get("result")
            if result is None and (value.get("data") or str(value.get("id", "")).startswith("video-")):
                result = value
            if (op.get("delivery_mode") == "async" and isinstance(result, dict) and "muse" in result
                    and cloud.safe_muse_meta(result["muse"]) != meta):
                raise cloud.CloudError("project_result_binding_mismatch", unknown=True)
            self.restore_missing_receipt(op, meta, result)
            if isinstance(result, dict) and (result.get("data") or op["kind"] == "video" and result.get("id")):
                self.accept(op, {**result, "muse": meta})
            self.merge_meta(meta)
            if meta["state"] in ("failed", "unknown"):
                op["state"] = meta["state"]
                error = value.get("error")
                if isinstance(error, dict) and error.get("code") in cloud.SAFE_CODES:
                    op["error"] = error["code"]
                self.save()
                return self.summary()
            if op["kind"] == "video" and op.get("video_id"):
                video = self.client.with_options(**op["binding"]).call("GET", "/v1/videos/" + op["video_id"])
                if video.get("id") != op["video_id"]:
                    raise cloud.CloudError("project_video_id_changed", unknown=True)
                state = video.get("status")
                if state in ("failed", "unknown"):
                    op["state"] = state
                    self.save()
                    return self.summary()
                op["state"] = "completed" if state == "completed" and meta["state"] == "completed" else "in_progress"
            elif meta["state"] == "completed":
                if not isinstance(result, dict) or not result.get("data"):
                    op.update(state="needs_reconciliation", error="project_completed_image_result_missing")
                    self.save()
                    raise cloud.CloudError("project_completed_image_result_missing", unknown=True)
                op["state"] = "completed"
            else:
                op["state"] = "in_progress"
            self.save()
            if op["state"] == "completed":
                self.download(op)
                return self.summary()
            if not wait:
                return self.summary()
            if time.monotonic() >= deadline:
                raise cloud.CloudError("wait_timeout_query_same_operation", unknown=True)
            time.sleep(min(5, max(0, deadline - time.monotonic())))

    def download(self, op):
        bound = self.client.with_options(**op["binding"])
        if op["kind"] == "video":
            resources = [(op["video_id"], "/v1/videos/" + op["video_id"] + "/content", ".mp4")]
        else:
            resources = []
            for item in op["result"]["data"]:
                fid = item.get("file_id") or item["url"].split("/")[3]
                suffix = {"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp", "image/gif": ".gif"}.get(item.get("mime_type"), ".img")
                resources.append((fid, item["url"], suffix))
        for resource, path, suffix in resources:
            target = Path(op["output_dir"]) / (resource + suffix)
            previous = next((v for v in op["outputs"] if v.get("resource_id") == resource and v.get("output") == str(target)), None)
            if target.exists():
                if not previous or digest(target.read_bytes()) != previous.get("sha256"):
                    raise cloud.CloudError("output_exists_without_matching_saved_sha")
                if previous.get("container_verified"):
                    continue
                result = previous
            else:
                result = bound.download(path, target)
                previous = {**result, "resource_id": resource, "container_verified": False}
                op["outputs"].append(previous)
                self.save()
            if op["kind"] == "video":
                with target.open("rb") as inp:
                    header = inp.read(12)
                if len(header) < 12 or header[4:8] != b"ftyp":
                    raise cloud.CloudError("downloaded_video_container_invalid")
            else:
                previous["mime_type"] = downloaded_image_mime(target, result.get("mime_type"))
                previous["reference_eligible"] = result["bytes"] <= cloud.MAX_IMAGE
            previous["container_verified"] = True
            asset = {"asset_id": "asset-" + result["sha256"][:32], "source_path": result["output"],
                "sha256": result["sha256"], "kind": op["kind"], "mime_type": previous.get("mime_type"),
                "reference_eligible": previous.get("reference_eligible", False),
                "parents": [a["asset_id"] for a in op["input"]["assets"] if a.get("asset_id")]}
            asset["video_id" if resource.startswith("video-") else "file_id"] = resource
            if not any(a.get("file_id") == asset.get("file_id") and a.get("video_id") == asset.get("video_id")
                    and a.get("sha256") == asset["sha256"] for a in self.data["assets"]):
                self.data["assets"].append(asset)
            self.save()


def build_parser():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--manifest", type=Path, required=True)
    commands = parser.add_subparsers(dest="command", required=True)
    create = commands.add_parser("create", help="Create/bind a project; zero model calls.")
    create.add_argument("--title")
    create.add_argument("--client-id")
    commands.add_parser("open", help="Verify existing binding, GET only.")
    commands.add_parser("status", help="Verify and show existing binding, GET only.")
    for kind in ("image", "edit", "video"):
        media = commands.add_parser(kind)
        media.add_argument("prompt")
        media.add_argument("--request-id", required=True, type=cloud.request_id_arg)
        if kind != "video":
            media.add_argument("--n", type=int, choices=range(1, 5), default=1)
        cloud.add_refs(media)
        media.add_argument("--output-dir", type=Path)
    resume = commands.add_parser("resume", help="Query original operation; no new creation.")
    resume.add_argument("--request-id", type=cloud.request_id_arg)
    resume.add_argument("--recover", action="store_true", help="Explicit original-turn recovery, never new creation.")
    resume.add_argument("--wait", action="store_true")
    resume.add_argument("--timeout", type=int, default=900)
    resume.add_argument("--output-dir", type=Path)
    return parser


def main(argv=None, *, client=None):
    args = build_parser().parse_args(argv)
    try:
        if args.command in ("image", "edit", "video") and (not args.prompt.strip() or len(args.prompt.encode()) > 64 * 1024):
            raise cloud.CloudError("prompt_size_limit")
        if args.command == "resume" and args.timeout <= 0:
            raise cloud.CloudError("positive_wait_timeout_required")
        project = Project(args.manifest, client or cloud.Client())
        with project.locked():
            if args.command == "create":
                result = project.create(args.title, args.client_id)
            elif args.command in ("open", "status"):
                result = project.open()
            elif args.command == "resume":
                result = project.resume(args.request_id, recover=args.recover, wait=args.wait,
                    timeout=args.timeout, output_dir=args.output_dir)
            else:
                result = project.submit(args.command, args)
        print(json.dumps(result, ensure_ascii=False, indent=2))
        return 0
    except cloud.CloudError as exc:
        print(json.dumps(cloud.error_summary(exc)), file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        print('{"error":"interrupted_keep_project_and_receipt","delivery_unknown":true,"automatic_retry":false}', file=sys.stderr)
        return 130
    except (OSError, ValueError, TypeError, KeyError, IndexError):
        print('{"error":"project_local_state_or_response_error","automatic_retry":false}', file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
