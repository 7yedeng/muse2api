import hashlib
import importlib.util
import json
from pathlib import Path
import unittest

ROOT=Path(__file__).resolve().parents[1]
class Tests(unittest.TestCase):
    def test_sdk_patch_is_pinned_and_paths_stay_local(self):
        value=json.loads((ROOT/"advanced/sdk-patch-manifest.json").read_text(encoding="utf-8"))
        self.assertEqual(hashlib.sha256((ROOT/"advanced/sdk.patch").read_bytes()).hexdigest(),value["patch_sha256"])
        self.assertEqual("573014e7fca56a223b58392ff19cca087e0816d0",value["commit"])
        for row in value["files"]:
            self.assertFalse(Path(row["path"]).is_absolute())
            self.assertNotIn("..",Path(row["path"]).parts)
    def test_exact_line_reviews_never_exempt_provider_tokens_or_private_keys(self):
        data=json.loads((ROOT/"scripts/audit-public-lines.json").read_text(encoding="utf-8"))
        for row in data["reviewed_lines"]:
            self.assertIn(row["rule"],("non-example-ip","cookie-header-literal","credential-literal"))
            if row["rule"]!="non-example-ip":self.assertEqual("advanced/sdk.patch",row["file"])
            self.assertEqual(64,len(row["line_sha256"]))
    def test_generated_sdk_is_not_a_tracked_release_directory(self):
        spec=importlib.util.spec_from_file_location("release_audit",ROOT/"scripts/audit_release.py")
        audit=importlib.util.module_from_spec(spec);spec.loader.exec_module(audit)
        self.assertEqual("private-directory",audit.path_problem("scripts/runtime/session.enc"))
        self.assertIsNotNone(audit.path_problem("runtime/advanced-sdk/muse/proto.go"))

if __name__=="__main__":unittest.main()
