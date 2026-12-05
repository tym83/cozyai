"""Check the loaded OpenSSL runtime, not just its scanner package metadata."""
import pathlib
import ssl

assert ssl.OPENSSL_VERSION_INFO[:3] >= (3, 5, 10), ssl.OPENSSL_VERSION
metadata = pathlib.Path("/var/lib/dpkg/status.d/libssl3t64").read_text()
assert "Package: libssl3t64\n" in metadata
assert "Status: install ok installed\n" in metadata
print("patched OpenSSL runtime passed:", ssl.OPENSSL_VERSION)
