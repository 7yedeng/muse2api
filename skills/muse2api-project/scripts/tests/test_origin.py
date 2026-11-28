import os
from pathlib import Path
import sys
import unittest
from unittest.mock import patch

sys.path.insert(0,str(Path(__file__).resolve().parents[1]))
import muse_cloud as cloud

class Tests(unittest.TestCase):
    def test_origin_is_explicit_and_normalizes_v1(self):
        with patch.dict(os.environ,{"MUSE_BASE_URL":"https://api.example.com/v1/"}):
            self.assertEqual("https://api.example.com",cloud.configured_origin())
    def test_remote_http_and_credential_urls_are_rejected(self):
        for value in ("http://api.example.com","https://user:password@api.example.com","https://api.example.com/?key=value","https://api.example.com/#fragment"):
            with self.subTest(value=value),patch.dict(os.environ,{"MUSE_BASE_URL":value}),self.assertRaises(ValueError):cloud.configured_origin()
    def test_same_key_has_distinct_receipt_scope_for_different_origins(self):
        with patch.object(cloud,"BASE_URL","https://one.example.com"):
            one=cloud.Client(key_loader=lambda:"fake-key")
        with patch.object(cloud,"BASE_URL","https://two.example.com"):
            two=cloud.Client(key_loader=lambda:"fake-key")
        self.assertNotEqual(one.scope,two.scope)
    def test_origin_case_and_default_port_do_not_split_scope(self):
        with patch.dict(os.environ,{"MUSE_BASE_URL":"https://API.EXAMPLE.COM:443/v1/"}):
            self.assertEqual("https://api.example.com",cloud.configured_origin())

if __name__=="__main__":unittest.main()
