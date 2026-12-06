"""Check the loaded OpenSSL runtime, not just its scanner package metadata."""
import pathlib
import ssl

# OpenSSL 3 encodes MNN00PP0: Python's legacy VERSION_INFO tuple keeps the
# patch in its fourth field, so comparing its first three fields is incorrect.
assert ssl.OPENSSL_VERSION_NUMBER >= 0x305000A0, ssl.OPENSSL_VERSION
metadata = pathlib.Path("/var/lib/dpkg/status.d/libssl3t64").read_text()
assert "Package: libssl3t64\n" in metadata
assert "Status: install ok installed\n" in metadata
print("patched OpenSSL runtime passed:", ssl.OPENSSL_VERSION)
