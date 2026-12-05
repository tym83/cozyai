#!/bin/sh
# Copy only selected runtime libraries/data and their real Debian package metadata.
# Builder compilers, package managers and shells never enter the final image.
set -eu
mkdir -p /runtime/var/lib/dpkg/status.d
for package in "$@"; do
  dpkg-query -s "$package" > "/runtime/var/lib/dpkg/status.d/$package"
  dpkg-query -L "$package" | while IFS= read -r path; do
    case "$path" in
      /usr/lib/*|/lib/*|/usr/share/misc/*|/usr/share/file/*|/usr/share/doc/*/copyright|/etc/libibverbs.d/*)
        if [ -f "$path" ] || [ -L "$path" ]; then cp -a --parents "$path" /runtime; fi
        ;;
    esac
  done
done
