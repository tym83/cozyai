# DocumentDB image qualification

`Dockerfile.workbench-documentdb` builds the prepared DocumentDB 1.2-0 C extensions
and PostgreSQL-hosted gateway for PostgreSQL 17.12 / Linux amd64. The PostgreSQL
operand and Rust 1.97.0 bases are pinned by OCI index digest. PostgreSQL headers
must match the operand package version; missing versions fail the build. Both
`pg_config` and the server binary must report 17.12. Cargo uses the upstream lock;
the source archive and reviewed edits are verified by the
[source preparer](workbench-documentdb-source.md).

The runtime retains UID 26 from CloudNativePG. It contains the C extensions,
prepared gateway library, source receipt, Cargo lock, upstream notices and Rust
runtime copyright documents. Runtime package versions are taken from the build
stage; required shared libraries are checked before completing the image. Rust,
compilers, Node and PyMongo are confined to build/qualification stages.

The `qualification` stage extends that runtime with hash-pinned Node 24.12.0,
PyMongo 4.20.2 / dnspython 2.9.2 and the locked Mongoose contract. It fetches the
six immutable/hash-verified LibreChat schema/method/helper/license files during build. CI runs
the physical-standby promotion and storage contract with **network disabled**,
**2 CPUs**, **3 GiB memory** and a **240-second** fixture limit. The Mongoose
message and refresh contracts each retain an independent **120-second** limit. Fixture ports, synthetic
credentials, primary-port handover and cleanup are documented in the source
runbook. This is local runtime qualification, not AppCluster/operator acceptance.

Run only in a Linux builder or CI:

```sh
docker build --platform linux/amd64 -f Dockerfile.workbench-documentdb \
  --target qualification -t workbench-documentdb:qualification .
docker run --rm --network=none --cpus=2 --memory=3g workbench-documentdb:qualification
docker build --platform linux/amd64 -f Dockerfile.workbench-documentdb \
  --target final -t workbench-documentdb:candidate .
```

The image is a qualification candidate and is **not in the automatic publication
matrix**. These builds do not claim complete license approval, an installed CNPG
Cluster, backup/fencing validation or LibreChat encrypted/current-ACL history.
Before release, retain the exact image digest/SBOM, source correspondence,
redistribution evidence, signatures and deployment acceptance. No SSPL MongoDB,
FerretDB compatibility assumption or PostGIS dependency is introduced.

`notices.py` copies source license directories and nested notices, preserves SPDX
copyright lines and emits hashes/provenance. Missing notices fail unless an exact
version/license/VCS-bound supplement is present. Supplements distinguish actual
upstream license files from licensing declarations and reference text; see the
[supplementary-notice explanation](../images/workbench-documentdb/supplemental-notices/README.md).
The output explicitly says `notices_not_license_approval`.

Sources: [CloudNativePG operand images](https://github.com/cloudnative-pg/postgres-containers),
[container requirements](https://cloudnative-pg.io/docs/current/container_images/).

The Cargo declaration gate accepts only the exact reviewed expressions in
`licenses.py`. OR choices select an available permissive license; AND clauses
retain both obligations, including Unicode-3.0. Unknown, missing or restrictive
expressions stop notice publication. The inventory records both declared and
selected licenses. This gate covers declarations from the pinned Cargo graph;
it does not infer licensing of vendored code, system packages or other image
layers. [OSI lists Unicode-3.0 as approved](https://opensource.org/license/unicode-3.0).

The build also compiles and installs DocumentDB's extended RUM module and both
RUM core libraries from that same verified source archive. PostgreSQL loads the
RUM core at startup; checking only the three primary extension/gateway libraries
is insufficient. CI checks all six libraries and then starts the actual server.
