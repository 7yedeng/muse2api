import importlib.util
from pathlib import Path
import sys
import unittest

SCRIPTS = Path(__file__).resolve().parents[1] / "scripts"
sys.path.insert(0, str(SCRIPTS))
spec = importlib.util.spec_from_file_location("advanced_listener_runner", SCRIPTS / "run_advanced.py")
runner = importlib.util.module_from_spec(spec)
spec.loader.exec_module(runner)


class AdvancedListenerTests(unittest.TestCase):
    def test_explicit_loopback_accounts_keep_separate_ports(self):
        for address in ("127.0.0.1:18688", "127.0.0.1:18691", "[::1]:18692"):
            self.assertEqual(address, runner.advanced_listener(address))

    def test_remote_host_or_url_cannot_expand_management_listener(self):
        for address in ("0.0.0.0:18688", "192.0.2.1:18688", "localhost:18688", "example.com:18688",
                        "127.0.0.1", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:18688/setup",
                        "name:secret@127.0.0.1:18688", "http://127.0.0.1:18688", "127.0.0.1:18688?x=1", "127.0.0.1:18688?", "127.0.0.1:18688#", "[::1%local]:18688"):
            with self.subTest(address=address), self.assertRaises(ValueError):
                runner.advanced_listener(address)


if __name__ == "__main__":
    unittest.main()
