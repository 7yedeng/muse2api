#!/usr/bin/env python3
"""Portable client for an explicitly configured Muse endpoint; Python standard library."""
from __future__ import annotations

import argparse
import base64
from datetime import datetime, timezone
import getpass
import hashlib
import http.client
import ipaddress
import json
import os
from pathlib import Path
import re
import struct
import sys
import time
from urllib.error import HTTPError, URLError
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener
import uuid
import warnings

def configured_origin():
    value = os.environ.get("MUSE_BASE_URL", "http://127.0.0.1:18688").rstrip("/")
    parsed = urlsplit(value)
    if parsed.path == "/v1":
        value = value[:-3]
        parsed = urlsplit(value)
    if (parsed.scheme not in ("http", "https") or not parsed.hostname or parsed.username or parsed.password
            or parsed.path or parsed.query or parsed.fragment):
        raise ValueError("invalid_muse_base_url")
    if parsed.scheme == "http" and parsed.hostname not in ("127.0.0.1", "localhost", "::1"):
        raise ValueError("https_required_for_remote_muse")
    try:
        host = parsed.hostname.encode("idna").decode("ascii").lower()
        port = parsed.port
    except (UnicodeError, ValueError):
        raise ValueError("invalid_muse_base_url") from None
    if port is not None and not 1 <= port <= 65535:
        raise ValueError("invalid_muse_base_url")
    if ":" in host:
        host = "[" + host + "]"
    if port and port != (443 if parsed.scheme == "https" else 80):
        host += ":" + str(port)
    return parsed.scheme + "://" + host

BASE_URL = configured_origin()
MAX_IMAGE = 10 * 1024 * 1024
MAX_ATTACHMENT = 1024 * 1024
MAX_REFS = 24 * 1024 * 1024
MAX_BODY = 36 * 1024 * 1024
MAX_RESPONSE = 16 * 1024 * 1024
MAX_DOWNLOAD = 512 * 1024 * 1024
ID_RE = re.compile(r"(?:file|video)-[0-9a-f]{48}\Z")
REQUEST_RE = re.compile(r"[A-Za-z0-9_.-]{1,128}\Z")
SAFE_CODES = frozenset({"invalid_api_key", "unauthorized", "forbidden", "insufficient_balance",
    "upstream_auth_required", "gateway_busy", "upstream_state_unknown", "upstream_error",
    "upstream_quota_exhausted", "upstream_rate_limited", "upstream_invalid_request",
    "upstream_refusal", "invalid_request", "unsupported_request", "not_found",
    "resource_not_found", "rate_limit_exceeded", "model_not_allowed", "account_unavailable",
    "local_api_unavailable_or_incomplete", "empty_upstream_response",
    "API_KEY_REQUIRED", "INVALID_API_KEY", "API_KEY_DISABLED", "GROUP_NOT_ALLOWED",
    "API_KEY_EXPIRED", "INSUFFICIENT_BALANCE", "muse_unavailable", "muse_pricing_unavailable",
    "rate_limit_error", "creative_operation_reserved", "creative_operation_running", "creative_operation_unknown",
    "creative_operation_failed", "creative_operation_pending", "creative_output_unavailable", "creative_store_unavailable",
    "invalid_conversation_id", "expected_revision_required", "native_ack_unavailable", "native_recovery_unavailable",
    "upstream_account_changed", "upstream_workspace_changed", "upstream_identity_unverified", "bound_operation_requires_context", "legacy_operation_conflict",
    "idempotency_conflict", "project_identity_exists", "conversation_not_found", "conversation_operation_pending",
    "conversation_revision_conflict", "creative_store_capacity", "creative_operation_state_changed",
    "invalid_output_limit", "turn_identity_required", "invalid_idempotency_key", "media_file_missing", "video_not_ready",
    "creative_endpoint_unsupported", "creative_task_unsupported", "trusted_owner_required",
    "muse_settlement_pending", "muse_admission_unavailable", "muse_settlement_unavailable",
    "muse_financial_close_pending", "invalid_request_error", "api_error", "authentication_error"})


class CloudError(Exception):
    def __init__(self, code, status=None, unknown=False, muse=None, dispatch_proof=None, billing=None):
        self.code, self.status, self.unknown, self.muse = code, status, unknown, muse
        self.dispatch_proof = dispatch_proof
        self.billing = billing
        super().__init__(code)


NOT_DISPATCHED_STATUSES = frozenset({400, 401, 403, 404, 409, 413, 415, 422, 429, 503})
DISPATCHED_ERROR_CODES = frozenset({"creative_operation_reserved", "creative_operation_running",
    "creative_operation_unknown", "creative_operation_pending", "conversation_operation_pending",
    "original_image_pending", "operation_in_progress", "operation_dispatch_unknown",
    "upstream_delivery_unknown", "bound_operation_requires_context", "legacy_operation_conflict",
    "idempotency_conflict", "billing_task_conflict", "upstream_state_unknown"})
CREATION_PATHS = frozenset({"/v1/videos", "/v1/images/generations", "/v1/images/edits"})


def safe_billing_meta(value):
    if not isinstance(value, dict):
        return None
    state, task = value.get("state"), value.get("request_id")
    if (state not in ("measurement_pending", "payment_pending", "running", "unknown", "failed", "settlement_unavailable", "close_pending")
            or not isinstance(task, str) or not re.fullmatch(r"[0-9a-f]{64}", task)):
        return None
    return {"state": state, "request_id": task}


def error_summary(error):
    value = {"error": error.code, "http_status": error.status,
        "delivery_unknown": error.unknown, "automatic_retry": False}
    billing = safe_billing_meta(error.billing)
    if billing is not None:
        value["billing"] = billing
    proof = error.dispatch_proof
    if (not error.unknown and isinstance(proof, dict) and proof.get("dispatch_state") == "not_dispatched"
            and isinstance(proof.get("billing_task_id"), str) and re.fullmatch(r"[0-9a-f]{64}", proof["billing_task_id"])):
        value.update(dispatch_state="not_dispatched", billing_task_id=proof["billing_task_id"])
    return value


def creation_fingerprint(path, body, binding):
    if binding:
        return hashlib.sha256(canonical({"version": 2, "path": path,
            "body_sha256": hashlib.sha256(body).hexdigest(), **binding})).hexdigest()
    return hashlib.sha256(path.encode() + b"\x00" + body).hexdigest()


def single_response_header(headers, name):
    # HTTPMessage preserves duplicate physical headers; a generic mapping
    # cannot prove that duplicates were not collapsed by a custom transport.
    if not callable(getattr(headers, "get_all", None)):
        return None
    values = headers.get_all(name, [])
    return values[0] if len(values) == 1 and isinstance(values[0], str) else None


def unambiguous_json(raw):
    def unique(pairs):
        value = {}
        for key, item in pairs:
            if key in value:
                raise ValueError("duplicate_json_field")
            value[key] = item
        return value
    return json.loads(raw, object_pairs_hook=unique)


def safe_dispatch_proof(value, *, origin, scope, path, request_id, binding, input_sha256):
    if not isinstance(value, dict):
        return None
    expected = {"source": "authenticated_http_response", "dispatch_state": "not_dispatched",
        "origin": origin, "scope_sha256": scope, "path": path,
        "request_id_sha256": hashlib.sha256(request_id.encode()).hexdigest(),
        "binding": binding, "input_sha256": input_sha256}
    if (any(value.get(key) != wanted for key, wanted in expected.items())
            or type(value.get("http_status")) is not int or value["http_status"] not in NOT_DISPATCHED_STATUSES
            or not isinstance(value.get("billing_task_id"), str)
            or not re.fullmatch(r"[0-9a-f]{64}", value["billing_task_id"])):
        return None
    return {**expected, "http_status": value["http_status"], "billing_task_id": value["billing_task_id"]}


class VerifiedOperationResponse(dict):
    """A dict with provenance validated from this request's real HTTP response."""
    def __init__(self, value, resolution):
        super().__init__(value)
        self.dispatch_resolution = resolution


def safe_operation_resolution(value, *, origin, scope, lookup_path, request_id, binding):
    if not isinstance(value, dict):
        return None
    expected = {"source": "authenticated_operation_lookup", "dispatch_state": "not_dispatched",
        "http_status": 200, "origin": origin, "scope_sha256": scope, "lookup_path": lookup_path,
        "request_id_sha256": hashlib.sha256(request_id.encode()).hexdigest(), "binding": binding}
    if (any(value.get(key) != wanted for key, wanted in expected.items())
            or type(value.get("http_status")) is not int
            or not isinstance(value.get("billing_task_id"), str)
            or not re.fullmatch(r"[0-9a-f]{64}", value["billing_task_id"])):
        return None
    return {**expected, "billing_task_id": value["billing_task_id"]}


def operation_response_resolution(response, *, method, path, request_id, binding, scope, value):
    if (method != "GET" or not binding or path != "/v1/muse/conversations/" + binding["conversation_id"] + "/operation"
            or not isinstance(request_id, str) or not REQUEST_RE.fullmatch(request_id)
            or response.status != 200 or not callable(getattr(response, "geturl", None))
            or response.geturl() != BASE_URL + path or not isinstance(value, dict)):
        return None
    state = single_response_header(response.headers, "X-Muse-Dispatch-State")
    task = single_response_header(response.headers, "X-Muse-Billing-Task")
    if state != "not_dispatched" or not isinstance(task, str) or not re.fullmatch(r"[0-9a-f]{64}", task):
        return None
    expected = {"object": "muse.operation", "state": "not_dispatched", "dispatch_state": state,
        "billing_task_id": task, "conversation_id": binding["conversation_id"], "request_id": request_id}
    if (any(value.get(key) != wanted for key, wanted in expected.items())
            or set(value) - (set(expected) | {"billing", "created_at"})
            or any(key in value for key in ("muse", "id", "turn_id", "pending_turn_id", "resource_id", "result", "data", "error"))
            or response.headers.get_all("X-Muse-Turn-Id", []) or response.headers.get_all("X-Muse-Turn-State", [])):
        return None
    contexts = response.headers.get_all("X-Muse-Conversation-Id", [])
    if contexts and (len(contexts) != 1 or contexts[0] != binding["conversation_id"]):
        return None
    if "billing" in value:
        billing = safe_billing_meta(value["billing"])
        if billing is None or billing["state"] != "failed" or billing["request_id"] != task:
            return None
    return {"source": "authenticated_operation_lookup", "dispatch_state": state, "billing_task_id": task,
        "http_status": 200, "origin": BASE_URL, "scope_sha256": scope, "lookup_path": path,
        "request_id_sha256": hashlib.sha256(request_id.encode()).hexdigest(), "binding": dict(binding)}


def response_proves_not_dispatched(error, *, method, path, request_id, body, binding, scope, value, candidate):
    if (method != "POST" or path not in CREATION_PATHS or error.code not in NOT_DISPATCHED_STATUSES
            or not isinstance(request_id, str) or not REQUEST_RE.fullmatch(request_id)
            or error.geturl() != BASE_URL + path or not isinstance(value, dict)
            or (candidate is not None and (not isinstance(candidate, str) or candidate in DISPATCHED_ERROR_CODES))):
        return None
    state = single_response_header(error.headers, "X-Muse-Dispatch-State")
    task = single_response_header(error.headers, "X-Muse-Billing-Task")
    if state != "not_dispatched" or not isinstance(task, str) or not re.fullmatch(r"[0-9a-f]{64}", task):
        return None
    project_headers = error.headers.get_all("X-Muse-Conversation-Id", [])
    if (project_headers and (len(project_headers) != 1 or not binding
            or project_headers[0] != binding["conversation_id"])):
        return None
    if error.headers.get_all("X-Muse-Turn-Id", []) or error.headers.get_all("X-Muse-Turn-State", []):
        return None
    # A contradictory turn/ACK/pending object cannot be converted into a local
    # terminal refusal by an otherwise well-formed pair of headers.
    financial = safe_billing_meta(value.get("billing"))
    if ("muse" in value or "billing" in value and financial is None
            or financial is not None and (financial["request_id"] != task or financial["state"] not in ("failed", "close_pending"))
            or value.get("object") in ("video", "muse.turn")
            or isinstance(value.get("id"), str) and value["id"].startswith(("mtu-", "video-", "file-"))
            or any(value.get(key) for key in ("turn_id", "pending_turn_id", "resource_id", "data"))
            or value.get("state") in ("reserved", "running", "unknown", "queued", "in_progress", "completed")
            or value.get("status") in ("queued", "in_progress", "completed", "unknown")
            or ("dispatch_state" in value and value["dispatch_state"] != state)
            or ("billing_task_id" in value and value["billing_task_id"] != task)
            or ("binding" in value and value["binding"] != binding)
            or ("conversation_id" in value and (not binding or value["conversation_id"] != binding["conversation_id"]))
            or ("request_id" in value and value["request_id"] != request_id)):
        return None
    return {"source": "authenticated_http_response", "dispatch_state": state,
        "billing_task_id": task, "http_status": error.code, "origin": BASE_URL,
        "scope_sha256": scope, "path": path, "request_id_sha256": hashlib.sha256(request_id.encode()).hexdigest(),
        "binding": dict(binding) if binding else None,
        "input_sha256": creation_fingerprint(path, body or b"", binding)}


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def load_key():
    key = os.environ.get("MUSE_API_KEY")
    if not key:
        if not sys.stdin.isatty():
            raise CloudError("muse_api_key_required")
        try:
            with warnings.catch_warnings():
                warnings.simplefilter("error", getpass.GetPassWarning)
                key = getpass.getpass("Muse API Key (hidden): ")
        except (getpass.GetPassWarning, EOFError):
            raise CloudError("hidden_key_input_unavailable") from None
    if not isinstance(key, str) or not key or any(c in key for c in "\r\n\x00"):
        raise CloudError("invalid_local_key")
    return key


def canonical(value):
    return json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":")).encode("utf-8")


def image_bytes(path):
    with Path(path).open("rb") as source:
        data = source.read(MAX_IMAGE + 1)
    if not data or len(data) > MAX_IMAGE:
        raise CloudError("reference_image_size_limit")
    if data.startswith(b"\x89PNG\r\n\x1a\n"):
        mime, ext = "image/png", ".png"
    elif data.startswith(b"\xff\xd8\xff"):
        mime, ext = "image/jpeg", ".jpg"
    elif data.startswith((b"GIF87a", b"GIF89a")):
        mime, ext = "image/gif", ".gif"
    elif data.startswith(b"RIFF") and data[8:12] == b"WEBP":
        mime, ext = "image/webp", ".webp"
    else:
        raise CloudError("reference_must_be_png_jpeg_webp_gif")
    return data, mime, "reference-" + hashlib.sha256(data).hexdigest() + ext


def attachment_mime(value):
    return {"application/pdf": "application/pdf", "video/mp4": "video/mp4",
            "audio/wav": "audio/wav", "audio/x-wav": "audio/wav", "audio/wave": "audio/wav",
            "audio/vnd.wave": "audio/wav", "audio/mpeg": "audio/mpeg", "audio/mp3": "audio/mpeg"}.get(value)


def valid_pdf(data):
    if (len(data) < 24 or not re.match(rb"%PDF-(?:1\.[0-7]|2\.0)", data)
            or b" obj" not in data or not data.rstrip().endswith(b"%%EOF")):
        return False
    index = data.rstrip().rfind(b"startxref")
    if index < 0:
        return False
    fields = data.rstrip()[index + len(b"startxref"):].split()
    return (len(fields) == 2 and fields[1] == b"%%EOF" and len(fields[0]) <= 20 and fields[0].isdigit()
            and 0 < int(fields[0]) < index)


def valid_wav(data):
    if len(data) < 44 or data[:4] != b"RIFF" or data[8:12] != b"WAVE" or int.from_bytes(data[4:8], "little") + 8 != len(data):
        return False
    offset, alignment, have_format, have_data = 12, 0, False, False
    while offset < len(data):
        if len(data) - offset < 8:
            return False
        kind, size = data[offset:offset+4], int.from_bytes(data[offset+4:offset+8], "little")
        start = offset + 8
        if size > len(data) - start:
            return False
        chunk = data[start:start+size]
        if kind == b"fmt ":
            if have_format or len(chunk) < 16:
                return False
            fmt, channels, rate, byte_rate, alignment, bits = struct.unpack("<HHIIHH", chunk[:16])
            if (fmt not in (1, 3) or not 1 <= channels <= 8 or not 0 < rate <= 384000
                    or not 0 < bits <= 64 or bits % 8 or alignment != channels * (bits // 8)
                    or byte_rate != rate * alignment):
                return False
            have_format = True
        elif kind == b"data":
            if not have_format or have_data or not size or size % alignment:
                return False
            have_data = True
        offset = start + size + size % 2
        if offset > len(data):
            return False
    return have_format and have_data


def mp3_frame_size(data):
    if len(data) < 4 or data[0] != 255 or data[1] & 224 != 224:
        return 0
    version, layer = (data[1] >> 3) & 3, (data[1] >> 1) & 3
    bitrate, sample = data[2] >> 4, (data[2] >> 2) & 3
    if version == 1 or layer != 1 or bitrate in (0, 15) or sample == 3:
        return 0
    rates, multiplier = [0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320], 144
    sample_rate = [44100, 48000, 32000][sample]
    if version != 3:
        rates, multiplier, sample_rate = [0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160], 72, sample_rate // 2
        if version == 0:
            sample_rate //= 2
    return multiplier * rates[bitrate] * 1000 // sample_rate + ((data[2] >> 1) & 1)


def valid_mp3(data):
    offset, frames = 0, 0
    if data.startswith(b"ID3"):
        if len(data) < 10 or data[3] not in (2, 3, 4) or any(b & 128 for b in data[6:10]):
            return False
        size = 0
        for byte in data[6:10]:
            size = size * 128 + byte
        offset = 10 + size + (10 if data[3] == 4 and data[5] & 16 else 0)
    while offset < len(data):
        if len(data) - offset == 128 and data[offset:offset+3] == b"TAG":
            return frames >= 2
        size = mp3_frame_size(data[offset:offset+4])
        if size < 4 or size > len(data) - offset:
            return False
        offset += size
        frames += 1
    return frames >= 2


def valid_mp4(data):
    found = {"ftyp": False, "movie": False, "payload": False, "video": False, "boxes": 0}
    brands = {b"isom", b"iso2", b"iso3", b"iso4", b"iso5", b"iso6", b"mp41", b"mp42", b"avc1", b"dash", b"M4V "}
    def walk(start, end, depth):
        if depth > 6:
            return False
        while start < end:
            found["boxes"] += 1
            if end - start < 8 or found["boxes"] > 10000:
                return False
            size, kind = struct.unpack(">I4s", data[start:start+8])
            header = 8
            if size == 1:
                if end - start < 16:
                    return False
                size, header = int.from_bytes(data[start+8:start+16], "big"), 16
            elif size == 0:
                size = end - start
            if size < header or size > end - start:
                return False
            begin, finish = start + header, start + size
            if depth == 0 and kind == b"ftyp":
                length = finish - begin
                if found["ftyp"] or length < 8 or length % 4:
                    return False
                found["ftyp"] = any(data[p:p+4] in brands for p in range(begin, finish, 4) if p != begin + 4)
            elif depth == 0 and kind == b"mdat":
                found["payload"] |= finish > begin
            elif (depth, kind) in ((0, b"moov"), (1, b"trak"), (2, b"mdia")):
                if depth == 0:
                    found["movie"] = True
                if not walk(begin, finish, depth + 1):
                    return False
            elif depth == 3 and kind == b"hdlr":
                found["video"] |= finish - begin >= 12 and data[begin+8:begin+12] == b"vide"
            start = finish
        return True
    return walk(0, len(data), 0) and all(found[k] for k in ("ftyp", "movie", "payload", "video"))


def attachment_container(data, declared=None):
    # Envelope/container checks only; no PDF execution, audio transcription or
    # codec decoding. The gateway independently checks every resolved resource.
    if not data or len(data) > MAX_ATTACHMENT:
        raise CloudError("attachment_size_limit")
    actual = ("application/pdf" if valid_pdf(data) else "audio/wav" if valid_wav(data)
              else "audio/mpeg" if valid_mp3(data) else "video/mp4" if valid_mp4(data) else None)
    if actual is None:
        raise CloudError("invalid_attachment_container")
    if declared is not None and attachment_mime(declared) != actual:
        raise CloudError("attachment_mime_mismatch")
    return actual


def upload_bytes(path):
    with Path(path).open("rb") as source:
        data = source.read(MAX_IMAGE + 1)
    if (data.startswith((b"\x89PNG\r\n\x1a\n", b"\xff\xd8\xff", b"GIF87a", b"GIF89a"))
            or data.startswith(b"RIFF") and data[8:12] == b"WEBP"):
        return image_bytes(path)
    mime = attachment_container(data)
    ext = {"application/pdf": ".pdf", "audio/wav": ".wav", "audio/mpeg": ".mp3", "video/mp4": ".mp4"}[mime]
    return data, mime, "attachment-" + hashlib.sha256(data).hexdigest() + ext


def attachment_reference(value, declared=None, kind=None):
    if not isinstance(value, str) or not value:
        raise CloudError("invalid_attachment_reference")
    if re.fullmatch(r"file-[0-9a-f]{48}", value):
        return 0  # The server validates ownership, byte limits and actual MIME.
    if value.startswith("https://"):
        reference(value)
        if urlsplit(value).fragment or any(c.isspace() for c in value) or "\\" in value:
            raise CloudError("public_https_attachment_required")
        return 0  # Never fetch the attachment from the client during validation.
    try:
        encoded = value
        if value.startswith("data:"):
            header, encoded = value.split(",", 1)
            if not header.endswith(";base64"):
                raise ValueError
            data_mime = header[len("data:"):-len(";base64")]
            if attachment_mime(data_mime) is None or declared is not None and attachment_mime(declared) != attachment_mime(data_mime):
                raise CloudError("attachment_mime_mismatch")
            declared = data_mime
        if len(encoded) > (MAX_ATTACHMENT + 2) // 3 * 4:
            raise CloudError("attachment_size_limit")
        data = base64.b64decode(encoded, validate=True)
        if base64.b64encode(data).decode("ascii") != encoded:
            raise ValueError
    except ValueError:
        raise CloudError("invalid_attachment_reference") from None
    actual = attachment_container(data, declared)
    if kind == "audio" and not actual.startswith("audio/") or kind == "video" and actual != "video/mp4":
        raise CloudError("attachment_kind_mismatch")
    return len(data)


def attachment_part(part):
    kind = part.get("type")
    if kind == "input_audio" and set(part) == {"type", "input_audio"}:
        value = part["input_audio"]
        if not isinstance(value, dict) or set(value) - {"data", "format", "url", "file_id"}:
            raise CloudError("invalid_attachment_reference")
        if any(not isinstance(v, str) for v in value.values()):
            raise CloudError("invalid_attachment_reference")
        sources = [value.get(k) for k in ("data", "url", "file_id") if value.get(k)]
        fmt = value.get("format", "")
        if len(sources) != 1 or fmt not in ("", "wav", "mp3") or value.get("data") and not fmt:
            raise CloudError("invalid_attachment_reference")
        declared = {"wav": "audio/wav", "mp3": "audio/mpeg"}.get(fmt)
        return attachment_reference(sources[0], declared, "audio")
    if kind == "file" and set(part) == {"type", "file"}:
        value = part["file"]
        if (not isinstance(value, dict) or set(value) - {"file_id", "file_data", "file_url", "filename"}
                or any(not isinstance(v, str) for v in value.values())):
            raise CloudError("invalid_attachment_reference")
        sources = [value.get(k) for k in ("file_id", "file_data", "file_url") if value.get(k)]
        if len(sources) != 1:
            raise CloudError("invalid_attachment_reference")
        return attachment_reference(sources[0])
    if kind == "video_url" and set(part) == {"type", "video_url"}:
        value = part["video_url"]
        if isinstance(value, dict) and set(value) == {"url"}:
            value = value["url"]
        return attachment_reference(value, "video/mp4", "video")
    raise CloudError("unsupported_content")


def reference(value):
    if isinstance(value, dict):
        if set(value) == {"url"} or set(value) == {"file_id"}:
            value = next(iter(value.values()))
        else:
            raise CloudError("invalid_image_reference")
    if not isinstance(value, str) or not value:
        raise CloudError("invalid_image_reference")
    if re.fullmatch(r"file-[0-9a-f]{48}", value):
        return value
    if value.startswith("https://"):
        try:
            url = urlsplit(value)
            if not url.hostname or url.username is not None or url.password is not None or url.port not in (None, 443):
                raise ValueError
            if url.hostname.lower() in ("localhost", "localhost.localdomain"):
                raise ValueError
            try:
                if not ipaddress.ip_address(url.hostname).is_global:
                    raise ValueError
            except ValueError:
                if re.fullmatch(r"[0-9.]+", url.hostname) or ":" in url.hostname:
                    raise
        except ValueError:
            raise CloudError("public_https_image_required") from None
        return value  # The server validates DNS/public destinations and image content.
    try:
        encoded = value
        if value.startswith("data:"):
            header, encoded = value.split(",", 1)
            if header not in {"data:image/png;base64", "data:image/jpeg;base64", "data:image/webp;base64", "data:image/gif;base64"}:
                raise ValueError
        if len(encoded) > (MAX_IMAGE + 2) // 3 * 4:
            raise ValueError
        data = base64.b64decode(encoded, validate=True)
        if not data or len(data) > MAX_IMAGE:
            raise ValueError
    except ValueError:
        raise CloudError("invalid_image_reference") from None
    return value


def collect_refs(args, chat=False):
    paths = list(args.reference or [])
    if chat:
        paths = []
    refs = [reference(v) for v in (args.file_id or []) + (args.image_url or [])]
    total = 0
    for path in (args.data_image or []) + ((args.reference or []) if chat else []):
        data, mime, _ = image_bytes(path)
        total += len(data)
        refs.append("data:" + mime + ";base64," + base64.b64encode(data).decode("ascii"))
    files = []
    for path in paths:
        data, mime, name = image_bytes(path)
        total += len(data)
        files.append(("input_reference", data, mime, name))
    if len(refs) + len(files) > 4 or total > MAX_REFS:
        raise CloudError("combined_reference_limit")
    if refs and files:
        raise CloudError("choose_json_or_multipart_references")
    return refs, files


def multipart(fields, files, request_id=None):
    boundary = "muse-" + (hashlib.sha256(request_id.encode()).hexdigest() if request_id else uuid.uuid4().hex)
    parts = []
    for key, value in sorted(fields.items()):
        if isinstance(value, bool):
            value = "true" if value else "false"
        parts.append((f'--{boundary}\r\nContent-Disposition: form-data; name="{key}"\r\n\r\n{value}\r\n').encode("utf-8"))
    for field, data, mime, filename in files:
        parts.append((f'--{boundary}\r\nContent-Disposition: form-data; name="{field}"; filename="{filename}"\r\nContent-Type: {mime}\r\n\r\n').encode("ascii") + data + b"\r\n")
    parts.append(f"--{boundary}--\r\n".encode("ascii"))
    return b"".join(parts), "multipart/form-data; boundary=" + boundary


def validate_chat(value):
    if (not isinstance(value, dict) or set(value) - {"model", "messages", "stream"}
            or value.get("model") != "muse-default" or not isinstance(value.get("stream", False), bool)):
        raise CloudError("unsupported_chat_contract")
    messages = value.get("messages")
    if not isinstance(messages, list) or not 1 <= len(messages) <= 64:
        raise CloudError("invalid_messages")
    reference_count, reference_total = 0, 0
    for message in messages:
        if (not isinstance(message, dict) or set(message) != {"role", "content"}
                or message["role"] not in ("system", "developer", "user", "assistant")):
            raise CloudError("invalid_message")
        content = message["content"]
        if isinstance(content, str):
            continue
        if message["role"] != "user" or not isinstance(content, list) or not content:
            raise CloudError("unsupported_content")
        for part in content:
            if not isinstance(part, dict):
                raise CloudError("unsupported_content")
            if part.get("type") == "text" and set(part) == {"type", "text"} and isinstance(part["text"], str):
                continue
            if part.get("type") == "image_url" and set(part) == {"type", "image_url"}:
                ref = reference(part["image_url"])
                if not ref.startswith(("https://", "file-")):
                    reference_total += len(base64.b64decode(ref.split(",", 1)[-1], validate=True))
            else:
                reference_total += attachment_part(part)
            reference_count += 1
    if messages[-1]["role"] != "user" or reference_count > 4 or reference_total > MAX_REFS:
        raise CloudError("invalid_chat_references_or_final_role")
    body = canonical(value)
    if len(body) > (MAX_BODY if reference_count else 64 * 1024):
        raise CloudError("request_size_limit")
    return value


def read_sse(response):
    if response.status != 200 or response.headers.get("Content-Type", "").split(";", 1)[0].strip().lower() != "text/event-stream":
        raise CloudError("invalid_stream_response", response.status, True)
    parts, data_lines = [], []
    event, total, event_size, stopped = "", 0, 0, False
    while True:
        try:
            line = response.readline(1024 * 1024 + 1)
            if not line:
                raise CloudError("stream_incomplete", unknown=True)
            total += len(line)
            event_size += len(line)
            if total > MAX_RESPONSE or event_size > 1024 * 1024:
                raise CloudError("stream_size_limit", unknown=True)
            text = line.decode("utf-8").rstrip("\r\n")
        except (OSError, http.client.HTTPException, UnicodeError):
            raise CloudError("stream_interrupted", unknown=True) from None
        if text:
            field, sep, content = text.partition(":")
            if sep and field == "data":
                data_lines.append(content.removeprefix(" "))
            elif sep and field == "event":
                event = content.strip()
            continue
        event_size = 0
        if not data_lines:
            event = ""
            continue
        data = "\n".join(data_lines)
        data_lines.clear()
        if event == "error":
            raise CloudError("stream_error", unknown=True)
        event = ""
        if data == "[DONE]":
            if not stopped or not "".join(parts).strip():
                raise CloudError("stream_incomplete", unknown=True)
            return {"text": "".join(parts), "stream_validated": True}
        try:
            item = json.loads(data)
            if "error" in item:
                raise CloudError("stream_error", unknown=True)
            choice = item["choices"][0]
            if not isinstance(choice, dict) or not isinstance(choice.get("delta"), dict):
                raise ValueError
            content = choice["delta"].get("content", "")
            finish = choice["finish_reason"]
            if not isinstance(content, str) or finish not in (None, "stop") or stopped:
                raise ValueError
            parts.append(content)
            stopped = finish == "stop"
        except (ValueError, TypeError, KeyError, IndexError):
            raise CloudError("invalid_stream", unknown=True) from None


def safe_muse_meta(value):
    if not isinstance(value, dict):
        raise CloudError("invalid_muse_metadata", unknown=True)
    if not re.fullmatch(r"mcv-[0-9a-f]{48}", str(value.get("conversation_id", ""))):
        raise CloudError("invalid_muse_metadata", unknown=True)
    if not re.fullmatch(r"mtu-[0-9a-f]{48}", str(value.get("turn_id", ""))):
        raise CloudError("invalid_muse_metadata", unknown=True)
    for key in ("revision", "confirmed_revision"):
        if type(value.get(key)) is not int or value[key] < 0:
            raise CloudError("invalid_muse_metadata", unknown=True)
    if value["confirmed_revision"] > value["revision"] or value.get("state") not in ("reserved", "running", "unknown", "failed", "completed"):
        raise CloudError("invalid_muse_metadata", unknown=True)
    if "async" in value and type(value["async"]) is not bool:
        raise CloudError("invalid_muse_metadata", unknown=True)
    clean = {key: value[key] for key in ("conversation_id", "turn_id", "revision", "confirmed_revision", "state")}
    if value.get("async") is True:
        clean["async"] = True
    return clean


def safe_ack(path, result):
    if not isinstance(result, dict):
        raise CloudError("invalid_creation_acknowledgement", unknown=True)
    meta = {"muse": safe_muse_meta(result["muse"])} if "muse" in result else {}
    if result.get("object") == "muse.turn":
        binding = meta.get("muse", {})
        if (path not in ("/v1/images/generations", "/v1/images/edits")
                or result.get("kind") != "image" or result.get("async") is not True
                or binding.get("async") is not True or result.get("id") != binding.get("turn_id")
                or result.get("state") != binding.get("state") or binding.get("revision", 0) < 1
                or binding["state"] == "completed" and binding["confirmed_revision"] != binding["revision"]):
            raise CloudError("invalid_creation_acknowledgement", unknown=True)
        # A turn acknowledgement is a polling handle, never an image result.
        return {"id": result["id"], "object": "muse.turn", "kind": "image",
            "state": result["state"], "async": True, **meta}
    if path == "/v1/videos":
        if not isinstance(result.get("id"), str) or not re.fullmatch(r"video-[0-9a-f]{48}", result["id"]):
            raise CloudError("invalid_creation_acknowledgement", unknown=True)
        clean = {"id": result["id"]}
        for key, allowed in {"object": {"video"}, "model": {"muse-video"},
                "status": {"queued", "in_progress", "completed", "failed", "unknown"},
                "state": {"queued", "running", "completed", "failed", "unknown"}}.items():
            if isinstance(result.get(key), str) and result[key] in allowed:
                clean[key] = result[key]
        for key in ("progress", "created_at", "completed_at", "width", "height", "seconds"):
            if isinstance(result.get(key), (int, float)) and not isinstance(result[key], bool):
                clean[key] = result[key]
        if isinstance(result.get("file_id"), str) and re.fullmatch(r"file-[0-9a-f]{48}", result["file_id"]):
            clean["file_id"] = result["file_id"]
        if isinstance(result.get("download_url"), str) and re.fullmatch(r"/v1/(?:files/file-|videos/video-)[0-9a-f]{48}/content", result["download_url"]):
            clean["download_url"] = result["download_url"]
        return {**clean, **meta}
    data = result.get("data")
    if not isinstance(data, list) or not data:
        raise CloudError("invalid_creation_acknowledgement", unknown=True)
    clean = []
    for item in data:
        if not isinstance(item, dict) or not isinstance(item.get("url"), str) or not re.fullmatch(r"/v1/files/file-[0-9a-f]{48}/content", item["url"]):
            raise CloudError("invalid_creation_acknowledgement", unknown=True)
        image = {"url": item["url"]}
        if isinstance(item.get("file_id"), str) and re.fullmatch(r"file-[0-9a-f]{48}", item["file_id"]):
            image["file_id"] = item["file_id"]
        if item.get("mime_type") in ("image/png", "image/jpeg", "image/webp", "image/gif"):
            image["mime_type"] = item["mime_type"]
        for key in ("width", "height"):
            if isinstance(item.get(key), int) and not isinstance(item[key], bool):
                image[key] = item[key]
        clean.append(image)
    return {"data": clean, **({"created": result["created"]} if isinstance(result.get("created"), int) else {}), **meta}


class Client:
    def __init__(self, *, key_loader=None, opener=None, state_dir=None):
        self.key = (key_loader or load_key)()
        if not isinstance(self.key, str) or not self.key or any(c in self.key for c in "\r\n\x00"):
            raise CloudError("invalid_local_key")
        self.opener = opener or build_opener(ProxyHandler({}), NoRedirect())
        self.scope = hashlib.sha256((BASE_URL + "\x00" + hashlib.sha256(self.key.encode()).hexdigest()).encode()).hexdigest()
        self.state_dir = Path(state_dir).expanduser() if state_dir else Path.home() / ".muse-cloud-api"
        self._binding = None

    def with_options(self, *, conversation_id, expected_revision):
        if not isinstance(conversation_id, str) or not re.fullmatch(r"mcv-[0-9a-f]{48}", conversation_id):
            raise CloudError("invalid_conversation_id")
        if type(expected_revision) is not int or expected_revision < 0:
            raise CloudError("invalid_expected_revision")
        clone = object.__new__(type(self))
        clone.__dict__ = self.__dict__.copy()
        clone._binding = {"conversation_id": conversation_id, "expected_revision": expected_revision}
        return clone

    def open(self, method, path, body=None, content_type=None, request_id=None):
        if not re.fullmatch(r"/v1/[A-Za-z0-9_/-]+", path) or "//" in path:
            raise CloudError("invalid_api_path")
        if body is not None and len(body) > MAX_BODY:
            raise CloudError("request_size_limit")
        headers = {"Authorization": "Bearer " + self.key, "User-Agent": "Muse-Cloud-SOP/1.0", "Accept": "application/json", "Accept-Encoding": "identity"}
        if content_type:
            headers["Content-Type"] = content_type
        if request_id:
            headers["Idempotency-Key"] = request_id
        if self._binding:
            headers["X-Muse-Conversation-Id"] = self._binding["conversation_id"]
            headers["X-Muse-Expected-Revision"] = str(self._binding["expected_revision"])
        try:
            return self.opener.open(Request(BASE_URL + path, data=body, headers=headers, method=method), timeout=650)
        except HTTPError as exc:
            code = "http_error"
            meta = None
            billing = None
            value = candidate = None
            try:
                raw = exc.read(64 * 1024 + 1)
                if len(raw) > 64 * 1024:
                    raise ValueError("error_response_too_large")
                value = unambiguous_json(raw)
                error = value.get("error")
                candidate = (error.get("code") or error.get("type")) if isinstance(error, dict) else value.get("code")
                if candidate in SAFE_CODES:
                    code = candidate
                if isinstance(value, dict):
                    billing = safe_billing_meta(value.get("billing"))
                if isinstance(value, dict) and "muse" in value:
                    meta = safe_muse_meta(value["muse"])
            except (ValueError, OSError, AttributeError, TypeError, CloudError):
                pass
            finally:
                exc.close()
            proof = response_proves_not_dispatched(exc, method=method, path=path, request_id=request_id,
                body=body, binding=self._binding, scope=self.scope, value=value, candidate=candidate)
            raise CloudError(code, exc.code, method == "POST" and proof is None,
                muse=meta, dispatch_proof=proof, billing=billing) from None
        except (URLError, OSError, http.client.HTTPException):
            raise CloudError("transport_failed", unknown=method == "POST") from None

    def request(self, method, path, body=None, content_type=None, request_id=None):
        try:
            with self.open(method, path, body, content_type, request_id) as response:
                raw = response.read(MAX_RESPONSE + 1)
                if len(raw) > MAX_RESPONSE:
                    raise ValueError
                value = unambiguous_json(raw) if method == "GET" and path.endswith("/operation") else json.loads(raw)
                if not isinstance(value, dict) or ("error" in value and value.get("object") not in ("video", "muse.turn")):
                    raise ValueError
                resolution = operation_response_resolution(response, method=method, path=path,
                    request_id=request_id, binding=self._binding, scope=self.scope, value=value)
            if resolution is not None:
                return VerifiedOperationResponse(value, resolution)
            return value
        except (ValueError, OSError, http.client.HTTPException):
            raise CloudError("invalid_or_incomplete_response", unknown=method == "POST") from None

    def call(self, method, path, value=None):
        return self.request(method, path, canonical(value) if value is not None else None, "application/json" if value is not None else None)

    def chat(self, value):
        validate_chat(value)
        if value.get("stream"):
            with self.open("POST", "/v1/chat/completions", canonical(value), "application/json") as response:
                return read_sse(response)
        result = self.call("POST", "/v1/chat/completions", value)
        try:
            choice = result["choices"][0]
            if (not isinstance(choice, dict) or choice.get("finish_reason") != "stop"
                    or not isinstance(choice.get("message"), dict)
                    or not isinstance(choice["message"].get("content"), str)
                    or not choice["message"]["content"].strip()):
                raise ValueError
        except (KeyError, TypeError, IndexError, ValueError):
            raise CloudError("chat_not_complete", unknown=True) from None
        return result

    def create(self, path, value, files, request_id):
        if not isinstance(request_id, str) or not REQUEST_RE.fullmatch(request_id):
            raise CloudError("invalid_request_id")
        if path not in ("/v1/videos", "/v1/images/generations", "/v1/images/edits"):
            raise CloudError("invalid_creation_path")
        body, content_type = multipart(value, files, request_id) if files else (canonical(value), "application/json")
        if len(body) > MAX_BODY:
            raise CloudError("request_size_limit")
        folder = self.state_dir / self.scope
        folder.mkdir(parents=True, exist_ok=True, mode=0o700)
        receipt = folder / (hashlib.sha256(request_id.encode()).hexdigest() + ".json")
        fingerprint = creation_fingerprint(path, body, self._binding)
        record = {"request_id": request_id, "base_url": BASE_URL, "path": path, "scope_sha256": self.scope,
                  "input_sha256": fingerprint, "state": "submission_pending", "created_at": datetime.now(timezone.utc).isoformat()}
        if self._binding:
            record.update(fingerprint_version=2, binding=dict(self._binding))
        try:
            fd = os.open(receipt, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        except FileExistsError:
            try:
                previous = json.loads(receipt.read_text(encoding="utf-8"))
                if not isinstance(previous, dict):
                    raise ValueError
            except (ValueError, OSError):
                raise CloudError("receipt_unreadable_do_not_resubmit", unknown=True) from None
            if self._binding and previous.get("fingerprint_version") != 2:
                raise CloudError("legacy_receipt_not_bound_to_conversation")
            if previous.get("input_sha256") != fingerprint or previous.get("scope_sha256") != self.scope:
                raise CloudError("request_id_conflicts_with_saved_input")
            if previous.get("state") == "acknowledged" and isinstance(previous.get("result"), dict):
                return previous["result"]
            if previous.get("state") == "not_dispatched":
                proof = safe_dispatch_proof(previous.get("dispatch_proof"), origin=BASE_URL, scope=self.scope,
                    path=path, request_id=request_id, binding=self._binding, input_sha256=fingerprint)
                if proof is None or previous.get("base_url") != BASE_URL:
                    raise CloudError("saved_dispatch_proof_invalid_keep_rid", unknown=True)
                raise CloudError("request_not_dispatched_do_not_resubmit", proof["http_status"], dispatch_proof=proof)
            raise CloudError("request_already_submitted_do_not_resubmit", unknown=True)
        with os.fdopen(fd, "w", encoding="utf-8") as output:
            json.dump(record, output, ensure_ascii=False, indent=2)
            output.flush()
            os.fsync(output.fileno())

        def save():
            temp = receipt.with_name(receipt.name + ".tmp-" + uuid.uuid4().hex)
            fd = os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
            with os.fdopen(fd, "w", encoding="utf-8") as output:
                json.dump(record, output, ensure_ascii=False, indent=2)
                output.flush()
                os.fsync(output.fileno())
            os.replace(temp, receipt)

        try:
            result = self.request("POST", path, body, content_type, request_id)
            ack = safe_ack(path, result)
            if self._binding and ("muse" not in ack or ack["muse"]["conversation_id"] != self._binding["conversation_id"]):
                raise CloudError("creation_conversation_not_confirmed", unknown=True)
            if ack.get("object") == "muse.turn" and (not self._binding or value.get("async") is not True
                    or ack["muse"]["revision"] != self._binding["expected_revision"] + 1):
                raise CloudError("creation_conversation_not_confirmed", unknown=True)
        except BaseException as exc:
            proof = safe_dispatch_proof(getattr(exc, "dispatch_proof", None), origin=BASE_URL,
                scope=self.scope, path=path, request_id=request_id, binding=self._binding, input_sha256=fingerprint)
            if proof is not None and isinstance(exc, CloudError) and not exc.unknown and exc.muse is None:
                record.update(state="not_dispatched", dispatch_proof=proof,
                    error=exc.code if exc.code in SAFE_CODES else "http_error")
            else:
                record["state"] = "delivery_unknown_or_rejected"
                if isinstance(exc, CloudError) and exc.dispatch_proof is not None:
                    exc.unknown, exc.dispatch_proof = True, None
            if isinstance(exc, CloudError) and exc.muse and self._binding and exc.muse["conversation_id"] == self._binding["conversation_id"]:
                record["muse"] = exc.muse
            if isinstance(exc, CloudError) and exc.billing is not None:
                record["billing"] = exc.billing
            save()
            raise
        record.update(state="acknowledged", resource_id=ack.get("id"), result=ack)
        save()
        return result

    def download(self, path, output):
        target = Path(output).expanduser().resolve()
        if target.exists():
            raise CloudError("output_already_exists")
        target.parent.mkdir(parents=True, exist_ok=True)
        partial = target.with_name(target.name + ".part-" + uuid.uuid4().hex)
        size, digest = 0, hashlib.sha256()
        try:
            with self.open("GET", path) as response, partial.open("xb") as output_file:
                if response.status != 200 or response.headers.get("Content-Range") is not None:
                    raise CloudError("download_requires_complete_http_200", response.status)
                kind = response.headers.get("Content-Type", "").split(";", 1)[0].strip().lower()
                if not kind.startswith(("image/", "video/")) and kind not in ("application/octet-stream", "application/pdf", "audio/wav", "audio/x-wav", "audio/wave", "audio/vnd.wave", "audio/mpeg", "audio/mp3"):
                    raise CloudError("download_is_not_media")
                if response.headers.get("Content-Encoding", "identity").lower() != "identity":
                    raise CloudError("unexpected_content_encoding")
                small_attachment = kind == "application/pdf" or kind.startswith("audio/")
                download_limit = MAX_ATTACHMENT if small_attachment else MAX_DOWNLOAD
                declared = response.headers.get("Content-Length")
                if declared is not None and (not declared.isascii() or not declared.isdigit() or int(declared) > download_limit):
                    raise CloudError("invalid_download_length")
                while True:
                    chunk = response.read(1024 * 1024)
                    if not chunk:
                        break
                    size += len(chunk)
                    if size > download_limit:
                        raise CloudError("download_size_limit")
                    output_file.write(chunk)
                    digest.update(chunk)
                if not size or declared is not None and size != int(declared):
                    raise CloudError("download_incomplete_partial_preserved")
            # Validate small document/audio containers before publishing. The
            # existing generated-video path retains its 512 MiB download cap.
            with partial.open("rb") as source:
                prefix = source.read(12)
            sniffed_attachment = kind == "application/octet-stream" and (
                prefix.startswith((b"%PDF-", b"ID3")) or prefix[:4] == b"RIFF" and prefix[8:12] == b"WAVE" or mp3_frame_size(prefix))
            if small_attachment or sniffed_attachment:
                with partial.open("rb") as source:
                    attachment_container(source.read(MAX_ATTACHMENT + 1), None if kind == "application/octet-stream" else kind)
            # Same-directory hard link publishes atomically without overwriting
            # a file another process may have created during the download.
            os.link(partial, target)
            partial.unlink()
        except (OSError, http.client.HTTPException):
            raise CloudError("download_or_publish_failed_partial_preserved") from None
        return {"output": str(target), "bytes": size, "sha256": digest.hexdigest(), "mime_type": kind}


def request_id_arg(value):
    if not REQUEST_RE.fullmatch(value):
        raise argparse.ArgumentTypeError("request-id must contain 1-128 ASCII letters, digits, _, . or -")
    return value


def resource_arg(value):
    if not ID_RE.fullmatch(value):
        raise argparse.ArgumentTypeError("use an actual file- or video- ID")
    return value


def add_refs(parser):
    for flag in ("reference", "data-image", "file-id", "image-url"):
        parser.add_argument("--" + flag, action="append")


def build_parser():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--state-dir", type=Path, help="Receipt directory; default ~/.muse-cloud-api")
    commands = parser.add_subparsers(dest="command", required=True)
    commands.add_parser("models")
    chat = commands.add_parser("chat")
    chat.add_argument("prompt")
    chat.add_argument("--stream", action="store_true")
    add_refs(chat)
    commands.add_parser("chat-json").add_argument("path", type=Path)
    upload = commands.add_parser("upload")
    upload.add_argument("path", type=Path)
    upload.add_argument("--purpose", choices=("vision", "user_data", "assistants"), help="Default: vision for images, user_data for PDF/audio/MP4.")
    image = commands.add_parser("image")
    image.add_argument("prompt")
    image.add_argument("--request-id", required=True, type=request_id_arg)
    image.add_argument("--n", type=int, choices=range(1, 5), default=1)
    add_refs(image)
    video = commands.add_parser("video").add_subparsers(dest="action", required=True)
    create = video.add_parser("create")
    create.add_argument("prompt")
    create.add_argument("--request-id", required=True, type=request_id_arg)
    add_refs(create)
    for action in ("status", "wait", "download"):
        sub = video.add_parser(action)
        sub.add_argument("id", type=resource_arg)
        if action == "wait":
            sub.add_argument("--timeout", type=int, default=900)
        if action == "download":
            sub.add_argument("--output", required=True, type=Path)
    file_actions = commands.add_parser("file").add_subparsers(dest="action", required=True)
    for action in ("meta", "download"):
        sub = file_actions.add_parser(action)
        sub.add_argument("id", type=resource_arg)
        if action == "download":
            sub.add_argument("--output", required=True, type=Path)
    return parser


def main(argv=None, *, client=None):
    args = build_parser().parse_args(argv)
    try:
        value, files = None, []
        if args.command == "chat-json":
            if args.path.stat().st_size > MAX_BODY:
                raise CloudError("request_size_limit")
            value = validate_chat(json.loads(args.path.read_text(encoding="utf-8-sig")))
        elif args.command in ("chat", "image") or args.command == "video" and args.action == "create":
            if not args.prompt.strip() or len(args.prompt.encode("utf-8")) > 64 * 1024:
                raise CloudError("prompt_size_limit")
            refs, files = collect_refs(args, chat=args.command == "chat")
            if args.command == "chat":
                content = args.prompt if not refs else [{"type": "text", "text": args.prompt}] + [{"type": "image_url", "image_url": {"url": ref}} for ref in refs]
                value = validate_chat({"model": "muse-default", "messages": [{"role": "user", "content": content}], "stream": args.stream})
            else:
                value = {"model": "muse-image" if args.command == "image" else "muse-video", "prompt": args.prompt}
                if refs:
                    value["input_reference"] = refs
                if args.command == "image":
                    value.update(n=args.n, response_format="url")
        elif args.command == "upload":
            data, mime, name = upload_bytes(args.path)
            args.purpose = args.purpose or ("vision" if mime.startswith("image/") else "user_data")
            if not mime.startswith("image/") and args.purpose == "vision":
                raise CloudError("non_image_upload_requires_user_data_or_assistants")
            files = [("file", data, mime, name)]
        if args.command == "video" and args.action == "wait" and args.timeout <= 0:
            raise CloudError("positive_wait_timeout_required")
        client = client or Client(state_dir=args.state_dir)
        if args.command == "models":
            result = client.call("GET", "/v1/models")
        elif args.command in ("chat", "chat-json"):
            result = client.chat(value)
        elif args.command == "upload":
            body, content_type = multipart({"purpose": args.purpose}, files)
            result = client.request("POST", "/v1/files", body, content_type)
        elif args.command == "image" or args.command == "video" and args.action == "create":
            path = "/v1/videos" if args.command == "video" else "/v1/images/edits" if files or value.get("input_reference") else "/v1/images/generations"
            result = client.create(path, value, files, args.request_id)
        else:
            expected_prefix = "video-" if args.command == "video" else "file-"
            if not args.id.startswith(expected_prefix):
                raise CloudError("wrong_resource_type")
            path = ("/v1/videos/" if args.command == "video" else "/v1/files/") + args.id
            if args.action == "download":
                result = client.download(path + "/content", args.output)
            elif args.action in ("meta", "status"):
                result = client.call("GET", path)
            else:
                deadline = time.monotonic() + args.timeout
                while True:
                    result = client.call("GET", path)
                    state = result.get("status")
                    if state == "completed":
                        break
                    if state in ("failed", "unknown", "cancelled", "canceled"):
                        raise CloudError("task_" + state, unknown=state == "unknown")
                    if state not in ("queued", "in_progress"):
                        raise CloudError("invalid_task_state")
                    if time.monotonic() >= deadline:
                        raise CloudError("wait_timeout_query_same_id", unknown=True)
                    time.sleep(min(5, max(0, deadline - time.monotonic())))
        print(json.dumps(result, ensure_ascii=False, indent=2))
        return 0
    except CloudError as exc:
        print(json.dumps(error_summary(exc)), file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        print('{"error":"interrupted_keep_receipt_and_task_id","delivery_unknown":true,"automatic_retry":false}', file=sys.stderr)
        return 130
    except (OSError, ValueError, TypeError, KeyError, IndexError, http.client.HTTPException):
        print('{"error":"local_io_or_response_error","automatic_retry":false}', file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
