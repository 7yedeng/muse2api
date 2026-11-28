from contextlib import redirect_stdout,redirect_stderr
from io import StringIO
from pathlib import Path
from unittest.mock import patch
import sys
import unittest

sys.path.insert(0,str(Path(__file__).resolve().parents[1]/"scripts"))
import project

class Tests(unittest.TestCase):
    def test_local_help_ignores_remote_origin(self):
        with patch.dict("os.environ",{"MUSE_BASE_URL":"http://invalid.example.com/private"}),redirect_stdout(StringIO()),redirect_stderr(StringIO()):
            self.assertEqual(0,project.main(["--help"]))
    def test_help_never_reads_private_config(self):
        def forbidden(_):raise AssertionError("private config read")
        with redirect_stdout(StringIO()),redirect_stderr(StringIO()):
            self.assertEqual(0,project.main(["--help"],_reader=forbidden))
    def test_invalid_arguments_do_not_echo_or_read_config(self):
        out=StringIO()
        def forbidden(_):raise AssertionError("private config read")
        with redirect_stderr(out),redirect_stdout(out):
            self.assertEqual(1,project.main(["--manifest","p.json","--api-key","fake-secret"],_reader=forbidden))
        self.assertNotIn("fake-secret",out.getvalue())
    def test_configuration_error_is_redacted(self):
        out=StringIO()
        def failed(_):raise RuntimeError("fake-secret")
        with redirect_stderr(out),redirect_stdout(out):
            self.assertEqual(1,project.main(["--manifest","p.json","status"],_reader=failed))
        self.assertNotIn("fake-secret",out.getvalue())

if __name__=="__main__":unittest.main()
