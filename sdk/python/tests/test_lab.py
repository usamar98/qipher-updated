"""Offline checks for the Qipher SDK and the existing Lab server protocol."""

import os
import unittest
from unittest.mock import patch

from qipher_lab import Lab, LabError
from vetoprotocol_sandbox import Sandbox, SandboxError


@patch.dict(os.environ, {"LAB_API_KEY": "test-key", "LAB_API_URL": "https://lab.example.com"}, clear=True)
class LabTests(unittest.TestCase):
    def test_settings(self):
        os.environ.update(SANDBOX_API_KEY="old-key", SANDBOX_API_URL="https://old.example.com")
        client = Lab._make_client(None, None)
        self.assertEqual((client.api_key, client.api_url), ("test-key", "https://lab.example.com"))
        client = Lab._make_client("override", "https://custom.example.com/")
        self.assertEqual((client.api_key, client.api_url), ("override", "https://custom.example.com"))

        # A partially migrated configuration must not mix credentials across hosts.
        del os.environ["LAB_API_URL"]
        with self.assertRaisesRegex(ValueError, "LAB_API_URL"):
            Lab._make_client(None, None)
        del os.environ["LAB_API_KEY"]
        client = Lab._make_client(None, None)
        self.assertEqual((client.api_key, client.api_url), ("old-key", "https://old.example.com"))
        os.environ["LAB_API_URL"] = "https://lab.example.com"
        with self.assertRaisesRegex(ValueError, "LAB_API_KEY"):
            Lab._make_client(None, None)

    @patch("qipher_lab.lab._Client.json")
    def test_lifecycle(self, request):
        info = {"sandbox_id": "abc", "template": "base", "expires_at": "later"}
        request.return_value = info
        lab = Lab.create("base")
        self.assertEqual(lab.lab_id, "abc")
        self.assertEqual(lab.get_url(8080), "https://8080-abc.lab.example.com")
        self.assertEqual(request.call_args.args[:2], ("POST", "/sandboxes"))
        self.assertEqual(Lab.connect(lab_id=lab.lab_id).lab_id, lab.lab_id)
        request.assert_called_with("GET", "/sandboxes/abc")
        request.return_value = [info.copy()]
        self.assertEqual(Lab.list(), [{"lab_id": "abc", "template": "base", "expires_at": "later"}])
        request.assert_called_with("GET", "/sandboxes")

    @patch("qipher_lab.lab._Client.json")
    def test_original_import_and_id(self, request):
        self.assertIs(SandboxError, LabError)
        info = {"sandbox_id": "abc", "template": "base", "expires_at": "later"}
        request.return_value = info
        self.assertEqual(Sandbox.connect(sandbox_id="abc").sandbox_id, "abc")
        request.return_value = [info]
        self.assertEqual(Sandbox.list()[0]["sandbox_id"], "abc")
