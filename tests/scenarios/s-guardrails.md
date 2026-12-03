# S3: content encryption

For `off`, persist 0 content records. For `hashed`, persist only per-system
transit HMAC, no text. For `encrypted-full`, persist only transit ciphertext.
No plaintext can appear in audit payloads, HTTP errors, worker logs or DB rows.

Encrypt a unique fixture using a test system, retain a copy of its ciphertext,
rotate its transit key, then decrypt both pre/post-rotation records: 100% match.
Delete the system; the finalizer must remain while OpenBao is unavailable.
After recovery, require deletion <=60 seconds, and 0 successful decryptions
from current or copied ciphertext. Retrying deletion must succeed. Reusing a
system name creates a different UID/key and cannot decrypt the previous data.
Deleting its organization must delete the tier namespaces and all AISystems;
require the same 0-readable-ciphertext result for every system.

Run `go test -run 'PostgresContent|OpenBao' ./internal/contentlog -v` in CI/stand
with isolated Postgres and a disposable OpenBao dev instance. Never give the
application encryption token key-deletion privileges. Recovery procedures must
apply destruction tombstones before opening restored snapshots: restoring old
OpenBao key backups can resurrect deleted keys and is not crypto-shredding.

Scope here is application content. Volume and bucket encryption are separate
S3 checks owned by storage infrastructure and are not asserted by these tests.
