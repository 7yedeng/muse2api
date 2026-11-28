import hashlib
import importlib.util
from pathlib import Path
import tempfile
import unittest

ROOT=Path(__file__).resolve().parents[1]
spec=importlib.util.spec_from_file_location("sdk_preparer",ROOT/"scripts/prepare_advanced_sdk.py")
preparer=importlib.util.module_from_spec(spec);spec.loader.exec_module(preparer)

class Tests(unittest.TestCase):
    def fixture(self,root):
        (root/"muse").mkdir()
        (root/"muse/proto.go").write_bytes(b"package muse\n")
        (root/"go.mod").write_bytes(b"module example.org/sdk\n")
        return {name:hashlib.sha256((root/name).read_bytes()).hexdigest()
                for name in ("muse/proto.go","go.mod")}

    def test_full_tree_accepts_only_expected_source_and_metadata(self):
        with tempfile.TemporaryDirectory() as directory:
            root=Path(directory);expected=self.fixture(root)
            (root/"prepared.json").write_text("{}")
            preparer.verify_tree(root,expected,allow_marker=True)

    def test_extra_go_file_is_rejected(self):
        with tempfile.TemporaryDirectory() as directory:
            root=Path(directory);expected=self.fixture(root)
            (root/"muse/extra.go").write_bytes(b"package muse\n")
            with self.assertRaisesRegex(ValueError,"full_tree"):
                preparer.verify_tree(root,expected,allow_marker=True)

    def test_unpatched_module_file_change_is_rejected(self):
        with tempfile.TemporaryDirectory() as directory:
            root=Path(directory);expected=self.fixture(root)
            (root/"go.mod").write_bytes(b"module example.org/changed\n")
            with self.assertRaisesRegex(ValueError,"full_tree"):
                preparer.verify_tree(root,expected,allow_marker=True)

if __name__=="__main__":unittest.main()
