"""Offline contract tests; fake HTTP only, no environment Key or network."""
import base64
import contextlib
import hashlib
import importlib.util
import io
import json
from pathlib import Path
import struct
import tempfile
import unittest
from unittest.mock import patch
import wave

SOURCE = Path(__file__).resolve().parents[1] / "muse_cloud.py"
spec = importlib.util.spec_from_file_location("enhanced_client", SOURCE)
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)


def atom(kind, body):
    return struct.pack(">I4s", len(body) + 8, kind) + body


def fixtures():
    # Envelope fixtures, deliberately not claimed to decode as real MP3/MP4.
    pdf = b"%PDF-1.4\n1 0 obj\n<<>>\nendobj\n"
    pdf += b"xref\n0 1\n0000000000 65535 f \ntrailer\n<<>>\nstartxref\n" + str(len(pdf)).encode() + b"\n%%EOF\n"
    out = io.BytesIO()
    with wave.open(out, "wb") as wav:
        wav.setparams((1, 2, 8000, 0, "NONE", "not compressed"))
        wav.writeframes(b"\0\0" * 80)
    header = b"\xff\xfb\x90\x00"
    mp3 = (header + b"\0" * (m.mp3_frame_size(header) - 4)) * 2
    mp4 = atom(b"ftyp", b"isom\0\0\0\0isom")
    mp4 += atom(b"moov", atom(b"trak", atom(b"mdia", atom(b"hdlr", b"\0" * 8 + b"vide"))))
    mp4 += atom(b"mdat", b"\x01")
    return {"application/pdf": pdf, "audio/wav": out.getvalue(), "audio/mpeg": mp3, "video/mp4": mp4}


def part(mime, data):
    encoded = base64.b64encode(data).decode()
    if mime.startswith("audio/"):
        return {"type": "input_audio", "input_audio": {"data": encoded, "format": "mp3" if mime == "audio/mpeg" else "wav"}}
    if mime == "application/pdf":
        return {"type": "file", "file": {"filename": "challenge.pdf", "file_data": "data:application/pdf;base64," + encoded}}
    return {"type": "video_url", "video_url": {"url": "data:video/mp4;base64," + encoded}}


def chat(parts):
    return {"model": "muse-default", "messages": [{"role": "user", "content": [{"type": "text", "text": "Read the attachments."}] + parts}]}


class Response(io.BytesIO):
    def __init__(self, data, mime="application/json", status=200, declared=None):
        super().__init__(data)
        self.status = status
        self.headers = {"Content-Type": mime, "Content-Length": str(len(data)) if declared is None else declared}


class Opener:
    def __init__(self, factory):
        self.factory, self.calls = factory, []
    def open(self, request, timeout):
        self.calls.append(request)
        return self.factory(request)


class Tests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.root = Path(self.temp.name)
        self.data = fixtures()
    def tearDown(self):
        self.temp.cleanup()
    def client(self, factory):
        opener = Opener(factory)
        return m.Client(key_loader=lambda: "offline-test-key", opener=opener, state_dir=self.root / "state"), opener
    def raises_code(self, expected, function):
        with self.assertRaises(m.CloudError) as caught:
            function()
        self.assertEqual(expected, caught.exception.code)

    def test_all_attachment_containers(self):
        for mime, data in self.data.items():
            self.assertEqual(mime, m.attachment_container(data, mime))
    def test_truncated_containers_rejected(self):
        for data in self.data.values():
            self.raises_code("invalid_attachment_container", lambda data=data: m.attachment_container(data[:12]))
    def test_mime_mismatch_rejected(self):
        self.raises_code("attachment_mime_mismatch", lambda: m.attachment_container(self.data["audio/wav"], "application/pdf"))
    def test_attachment_size_cap(self):
        self.raises_code("attachment_size_limit", lambda: m.attachment_container(b"x" * (m.MAX_ATTACHMENT + 1)))
    def test_all_inline_forms_and_mixed(self):
        self.assertEqual(chat([part(k, v) for k, v in self.data.items()]), m.validate_chat(chat([part(k, v) for k, v in self.data.items()])))
    def test_file_ids_and_https_without_network(self):
        fid = "file-" + "a" * 48
        parts = [{"type": "input_audio", "input_audio": {"file_id": fid}}, {"type": "file", "file": {"file_url": "https://example.com/challenge.pdf"}}, {"type": "video_url", "video_url": fid}]
        m.validate_chat(chat(parts))
    def test_private_https_rejected(self):
        self.raises_code("public_https_image_required", lambda: m.attachment_reference("https://127.0.0.1/audio.mp3"))
    def test_fragment_rejected(self):
        self.raises_code("public_https_attachment_required", lambda: m.attachment_reference("https://example.com/audio.mp3#secret"))
    def test_source_exclusivity(self):
        p = {"type": "input_audio", "input_audio": {"data": "AA==", "format": "wav", "file_id": "file-" + "a" * 48}}
        self.raises_code("invalid_attachment_reference", lambda: m.validate_chat(chat([p])))
    def test_wrong_attachment_kind_rejected(self):
        raw = base64.b64encode(self.data["application/pdf"]).decode()
        self.raises_code("attachment_mime_mismatch", lambda: m.validate_chat(chat([{"type": "input_audio", "input_audio": {"data": raw, "format": "wav"}}])))
    def test_non_user_attachment_rejected(self):
        body = chat([part("application/pdf", self.data["application/pdf"])])
        body["messages"].insert(0, {"role": "assistant", "content": body["messages"][0]["content"]})
        self.raises_code("unsupported_content", lambda: m.validate_chat(body))
    def test_combined_reference_count(self):
        p = part("application/pdf", self.data["application/pdf"])
        self.raises_code("invalid_chat_references_or_final_role", lambda: m.validate_chat(chat([p] * 5)))
    def test_combined_decoded_bytes(self):
        with patch.object(m, "MAX_REFS", 1):
            self.raises_code("invalid_chat_references_or_final_role", lambda: m.validate_chat(chat([part("application/pdf", self.data["application/pdf"])])))
    def test_tools_and_native_fields_still_rejected(self):
        for field in ("tools", "seconds", "size", "seed", "temperature"):
            body = chat([])
            body[field] = [] if field == "tools" else 1
            self.raises_code("unsupported_chat_contract", lambda body=body: m.validate_chat(body))
    def test_upload_defaults_and_purpose(self):
        for mime, data in self.data.items():
            path = self.root / (hashlib.sha256(data).hexdigest() + ".bin")
            path.write_bytes(data)
            client, opener = self.client(lambda req: Response(b'{"id":"file-test"}'))
            with contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(0, m.main(["upload", str(path)], client=client))
            self.assertIn(b"user_data", opener.calls[0].data)
            self.assertIn(mime.encode(), opener.calls[0].data)
    def test_nonimage_vision_rejected_before_send(self):
        path = self.root / "challenge.pdf"
        path.write_bytes(self.data["application/pdf"])
        client, opener = self.client(lambda req: self.fail("unexpected send"))
        with contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(1, m.main(["upload", str(path), "--purpose", "vision"], client=client))
        self.assertEqual([], opener.calls)
    def test_download_document_audio_container_and_hash(self):
        for mime, data in self.data.items():
            client, _ = self.client(lambda req, mime=mime, data=data: Response(data, mime))
            target = self.root / hashlib.sha256(data).hexdigest()
            result = client.download("/v1/files/file-" + "a" * 48 + "/content", target)
            self.assertEqual(data, target.read_bytes())
            self.assertEqual(hashlib.sha256(data).hexdigest(), result["sha256"])
    def test_invalid_document_not_published_partial_preserved(self):
        client, _ = self.client(lambda req: Response(b"invalid PDF", "application/pdf"))
        target = self.root / "invalid.pdf"
        self.raises_code("invalid_attachment_container", lambda: client.download("/v1/files/file-" + "a" * 48 + "/content", target))
        self.assertFalse(target.exists())
        self.assertEqual(1, len(list(self.root.glob("invalid.pdf.part-*"))))
    def test_download_mime_mismatch(self):
        client, _ = self.client(lambda req: Response(self.data["audio/wav"], "application/pdf"))
        self.raises_code("attachment_mime_mismatch", lambda: client.download("/v1/files/file-" + "a" * 48 + "/content", self.root / "mismatch.pdf"))
    def test_incomplete_download_not_published(self):
        raw = self.data["application/pdf"]
        client, _ = self.client(lambda req: Response(raw, "application/pdf", declared=str(len(raw) + 1)))
        self.raises_code("download_incomplete_partial_preserved", lambda: client.download("/v1/files/file-" + "a" * 48 + "/content", self.root / "incomplete.pdf"))
    def test_existing_target_no_overwrite(self):
        path = self.root / "keep.txt"
        path.write_text("keep")
        client, opener = self.client(lambda req: self.fail("unexpected send"))
        self.raises_code("output_already_exists", lambda: client.download("/v1/files/file-" + "a" * 48 + "/content", path))
        self.assertEqual("keep", path.read_text())
        self.assertEqual([], opener.calls)
    def test_creation_ack_reused_without_second_post(self):
        ack = {"id": "video-" + "a" * 48, "object": "video", "status": "queued"}
        client, opener = self.client(lambda req: Response(json.dumps(ack).encode()))
        value = {"model": "muse-video", "prompt": "offline only"}
        client.create("/v1/videos", value, [], "offline-video-001")
        client.create("/v1/videos", value, [], "offline-video-001")
        self.assertEqual(1, len(opener.calls))
    def test_creation_unknown_never_replayed(self):
        client, opener = self.client(lambda req: Response(b"broken-json"))
        value = {"model": "muse-video", "prompt": "offline only"}
        self.raises_code("invalid_or_incomplete_response", lambda: client.create("/v1/videos", value, [], "offline-video-unknown"))
        self.raises_code("request_already_submitted_do_not_resubmit", lambda: client.create("/v1/videos", value, [], "offline-video-unknown"))
        self.assertEqual(1, len(opener.calls))
    def test_oversized_xref_no_integer_conversion_crash(self):
        raw = b"%PDF-1.4\n1 0 obj\n<<>>\nendobj\nxref\nstartxref\n" + b"1" * 5000 + b"\n%%EOF"
        self.assertFalse(m.valid_pdf(raw))


if __name__ == "__main__":
    unittest.main()
