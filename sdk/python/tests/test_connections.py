"""Connection ownership tests that do not need a running Lab."""

import io
import socket
import threading
import unittest
import urllib.error
from unittest.mock import Mock, patch

from qipher_lab import Lab, LabError
from qipher_lab.lab import _CachedConnection, _Client, _Response
from vetoprotocol_sandbox import Sandbox


class ConnectionTests(unittest.TestCase):
    def test_short_lived_clients(self):
        for sdk in (Lab, Sandbox):
            with self.subTest(sdk=sdk), patch.object(sdk, "_make_client") as make:
                client = make.return_value
                client.json.return_value = []
                self.assertEqual(sdk.list(), [])
                client.close.assert_called_once_with()

        for call in (Lab.create, lambda: Lab.connect("missing"), Lab.list):
            with self.subTest(call=call), patch.object(Lab, "_make_client") as make:
                client = make.return_value
                client.json.side_effect = LabError(403, "denied")
                with self.assertRaisesRegex(LabError, "403: denied"):
                    call()
                client.close.assert_called_once_with()

    def test_lab_exit_closes_even_on_delete_failure(self):
        for status in (404, 500):
            with self.subTest(status=status), patch.object(Lab, "_make_client") as make:
                client = make.return_value
                client.json.return_value = {"sandbox_id": "abc", "template": "base", "expires_at": "later"}
                client.request.side_effect = LabError(status, "gone")
                lab = Lab.create()
                client.close.assert_not_called()
                if status == 404:
                    lab.kill()
                else:
                    with self.assertRaisesRegex(LabError, "500: gone"), lab:
                        pass
                client.close.assert_called_once_with()

    def test_proxy_error_closes_body(self):
        client = _Client("https://lab.example.com", "test")
        client._use_urllib = True
        body = io.BytesIO(b'{"error":"missing"}')
        error = urllib.error.HTTPError(client.api_url, 404, "Not Found", {}, body)
        with patch("urllib.request.urlopen", side_effect=error):
            with self.assertRaisesRegex(LabError, "404: missing"):
                client.request("GET", "/missing")
        self.assertTrue(body.closed)

    def test_failed_drain_discards_connection_and_response(self):
        response, conn = Mock(length=10), Mock()
        response.isclosed.return_value = False
        response.read.side_effect = ConnectionResetError()
        with self.assertRaises(ConnectionResetError):
            _Response(response, conn).close()
        response.close.assert_called_once_with()
        conn.close.assert_called_once_with()

    def test_thread_exit_preserves_the_callers_connection(self):
        client = _Client("http://lab.example.com", "test")
        self.addCleanup(client.close)
        main = client._connection(60)
        worker_socket = Mock()

        def use_connection():
            client._connection(60).sock = worker_socket

        thread = threading.Thread(target=use_connection)
        thread.start()
        thread.join()
        worker_socket.close.assert_called_once_with()
        self.assertIs(client._connection(60), main)

    def test_shutdown_wakes_a_blocked_reader_before_closing(self):
        # Simulate the main thread finalizing a daemon's live terminal stream.
        conn = Mock()
        cached = _CachedConnection(conn)
        thread = threading.Thread(target=cached.close)
        thread.start()
        thread.join()
        cached.close()
        self.assertEqual([name for name, _, _ in conn.mock_calls], ["sock.shutdown", "close"])
        conn.sock.shutdown.assert_called_once_with(socket.SHUT_RDWR)
