#!/bin/sh
# Runs in Dockerfile.workbench-documentdb's Debian 13 / PostgreSQL 17.12 builder.
set -eu
cd /work
pg_config=/usr/lib/postgresql/17/bin/pg_config
test "$("$pg_config" --version | cut -d ' ' -f 2)" = '17.12'
test "$(postgres --version | cut -d ' ' -f 3)" = 17.12
test "$(rustc --version | cut -d ' ' -f 2)" = 1.97.0
rustup component add rustfmt
# Debian's decimal math archive does not ship the pkg-config definition expected
# by this pinned DocumentDB source. Link the installed archive, never a replacement.
triplet=$(gcc -dumpmachine)
test -f "/usr/lib/$triplet/libbidgcc000.a"
cat > "/usr/lib/$triplet/pkgconfig/intelmathlib.pc" <<PC
prefix=/usr
libdir=\${prefix}/lib/$triplet
includedir=\${prefix}/include
Name: intelmathlib
Description: Intel Decimal Floating point math library
Version: 2.0u3
Cflags: -I\${includedir}
Libs: -L\${libdir} -lbidgcc000
PC
for component in pg_documentdb_core pg_documentdb pg_documentdb_extended_rum; do
 make -C "/work/source/$component" -j2 PG_CONFIG="$pg_config" with_llvm=no
 make -C "/work/source/$component" PG_CONFIG="$pg_config" with_llvm=no DESTDIR=/work/output install
done
export PGRX_PG_CONFIG_PATH="$pg_config"
cargo build --locked --release --lib --no-default-features --features pg17 \
 --manifest-path /work/source/pg_documentdb_gw_host/Cargo.toml
install -D -m 0644 /work/source/pg_documentdb_gw_host/target/release/libpg_documentdb_gw_host.so \
 /work/output/usr/lib/postgresql/17/lib/pg_documentdb_gw_host.so
# Freeze the exact runtime package versions selected in this build. The operand
# and build stage share the same immutable base; no build tools go into runtime.
: > /work/runtime-packages.txt
for package in libbson-1.0-0t64 libpcre2-8-0 postgresql-17-cron; do
 test "$(dpkg-query -W -f='${db:Status-Status}' "$package")" = installed
 version=$(dpkg-query -W -f='${Version}' "$package")
 test -n "$version"
 printf '%s=%s\n' "$package" "$version" >> /work/runtime-packages.txt
done
install -D -m 0644 /work/source/LICENSE /work/output/usr/share/doc/cozyai-documentdb/LICENSE
install -m 0644 /work/source/cozyai-source-receipt.json /work/output/usr/share/doc/cozyai-documentdb/source-receipt.json
cp /usr/share/doc/libintelrdfpmath-dev/copyright /work/output/usr/share/doc/cozyai-documentdb/intel-decimal-copyright

cargo metadata --locked --format-version 1 --filter-platform x86_64-unknown-linux-gnu \
 --no-default-features --features pg17 --manifest-path /work/source/pg_documentdb_gw_host/Cargo.toml \
 > /work/cargo-metadata.json
python3 /work/notices.py --metadata /work/cargo-metadata.json --source /work/source \
 --output /work/output/usr/share/doc/cozyai-documentdb/notices
cp /work/source/pg_documentdb_gw_host/Cargo.lock /work/output/usr/share/doc/cozyai-documentdb/Cargo.lock

rust_notices=$(rustc --print sysroot)/share/doc/rust
test -s "$rust_notices/COPYRIGHT-library.html"
cp "$rust_notices"/COPYRIGHT*.html /work/output/usr/share/doc/cozyai-documentdb/
