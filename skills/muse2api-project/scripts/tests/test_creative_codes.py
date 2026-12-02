from io import BytesIO
from pathlib import Path
import sys
import unittest
from urllib.error import HTTPError

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import muse_cloud as cloud


class Tests(unittest.TestCase):
    def test_fixed_creative_error_codes_survive_without_raw_messages(self):
        codes = ("upstream_identity_unverified", "upstream_workspace_changed", "idempotency_conflict", "project_identity_exists",
            "conversation_not_found", "conversation_operation_pending", "conversation_revision_conflict",
            "creative_store_capacity", "creative_operation_state_changed", "invalid_output_limit",
            "turn_identity_required", "invalid_idempotency_key", "media_file_missing", "video_not_ready",
            "muse_settlement_pending", "muse_admission_unavailable", "muse_settlement_unavailable",
            "muse_financial_close_pending", "muse_pricing_unavailable", "muse_unavailable", "upstream_state_unknown",
            "invalid_request_error", "api_error", "authentication_error")
        for code in codes:
            with self.subTest(code=code):
                class Opener:
                    def open(self, request, timeout=None):
                        raise HTTPError(request.full_url, 503, "fixture", {}, BytesIO(cloud.canonical(
                            {"error": {"code": code, "message": "must never echo private upstream body"}})))
                client = cloud.Client(key_loader=lambda: "synthetic-key", opener=Opener())
                with self.assertRaises(cloud.CloudError) as caught:
                    client.call("GET", "/v1/muse/capabilities")
                self.assertEqual(code, caught.exception.code)
                self.assertNotIn("private", str(caught.exception))


if __name__ == "__main__":
    unittest.main()
