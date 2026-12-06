#!/bin/sh
# Copy only selected runtime libraries/data and their real Debian package metadata.
# Builder compilers, package managers and shells never enter the final image.
set -eu
mkdir -p /runtime/var/lib/dpkg/status.d
# Carry the patched ABI-compatible OpenSSL runtime until the pinned distroless
# base includes it. Fail closed if the builder repository cannot supply the fix.
dpkg --compare-versions "$(dpkg-query -W -f='${Version}' libssl3t64)" ge '3.5.10-1~deb13u1'
for package in libssl3t64 "$@"; do
  dpkg-query -s "$package" > "/runtime/var/lib/dpkg/status.d/$package"
  dpkg-query -L "$package" | while IFS= read -r path; do
    case "$path" in
      /usr/lib/*|/lib/*|/usr/share/misc/*|/usr/share/file/*|/usr/share/doc/*/copyright|/etc/libibverbs.d/*)
        if [ -f "$path" ] || [ -L "$path" ]; then cp -a --parents "$path" /runtime; fi
        ;;
    esac
  done
done
