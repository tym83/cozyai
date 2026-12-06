"""Boundary fixtures for the OpenSSL 3 packed runtime version guard."""
import pathlib
import runpy
import unittest
from unittest.mock import patch


class OpenSSLGuardTest(unittest.TestCase):
    def test_runtime_version_boundaries(self):
        metadata = "Package: libssl3t64\nStatus: install ok installed\n"
        for number, accepted in [(0x30500090, False), (0x305000A0, True), (0x30600000, True)]:
            with self.subTest(number=hex(number)):
                with patch("ssl.OPENSSL_VERSION_NUMBER", number), patch("ssl.OPENSSL_VERSION", f"fixture {number:#x}"), patch.object(pathlib.Path, "read_text", return_value=metadata):
                    if accepted:
                        runpy.run_path(str(pathlib.Path(__file__).with_name("check-openssl.py")))
                    else:
                        with self.assertRaises(AssertionError):
                            runpy.run_path(str(pathlib.Path(__file__).with_name("check-openssl.py")))

    def test_metadata_required(self):
        with patch("ssl.OPENSSL_VERSION_NUMBER", 0x305000A0), patch.object(pathlib.Path, "read_text", return_value="Package: wrong\n"):
            with self.assertRaises(AssertionError):
                runpy.run_path(str(pathlib.Path(__file__).with_name("check-openssl.py")))


if __name__ == "__main__":
    unittest.main()
