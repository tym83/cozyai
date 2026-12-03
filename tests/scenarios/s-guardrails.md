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

The `lifecycle` guardrails CI job runs `TestKubernetesContentLifecycle` against
an isolated kind cluster, the pinned AISystem schema from its owning task,
real Postgres and OpenBao. It verifies finalizer installation, an injected
transit transport outage retaining deletion, a persisted fence rejecting writes,
recovery within 60 seconds, same-name/new-UID isolation, and real namespace
controller cascading deletion across prod/nonprod. All three copied ciphertexts
must fail decryption; all destroyed UIDs must reject writes. This verifies the
content-key side of tier deletion; AEP's organization-to-tier deletion trigger
still requires its own deployed integration check. The opt-in test may also run
on an explicitly disposable stand with the same environment variables; it
creates only unique `guardrails-s3-*` namespaces.
