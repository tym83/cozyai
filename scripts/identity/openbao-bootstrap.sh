#!/bin/sh
# Run under a bank-controlled short-lived OpenBao administrator credential.
# Never enable shell tracing: the environment contains privileged credentials.
set -eu
: "${BAO_ADDR:?HTTPS OpenBao address required}"
: "${BAO_TOKEN:?Short-lived bootstrap credential required}"
case "$BAO_ADDR" in https://*) ;; *) echo 'HTTPS required' >&2; exit 1;; esac
# Validate before ANY remote operation, including audit/mount setup.
: "${TENANT:?Tenant namespace required}"
case "$TENANT" in tenant-[a-z0-9]*) ;; *) echo "Invalid tenant" >&2; exit 1;; esac
case "$TENANT" in *[!a-z0-9-]*|*-) echo "Invalid tenant" >&2; exit 1;; esac
[ "${#TENANT}" -le 63 ] || { echo "Invalid tenant" >&2; exit 1; }
# Existing audit devices are preserved. The persistent log must be shipped to SIEM.
if ! bao audit list -format=json | jq -e 'has("cozyai/")' >/dev/null; then
  bao audit enable -path=cozyai file file_path=/openbao/audit/cozyai.json
fi
if ! bao secrets list -format=json | jq -e 'has("cozyai-transit/")' >/dev/null; then
  bao secrets enable -path=cozyai-transit transit
fi
# Operators must not receive transit export, backup, restore or deletion privileges.
bao write "cozyai-transit/keys/$TENANT" type=aes256-gcm96 exportable=false allow_plaintext_backup=false
bao policy write "cozyai-encryption-$TENANT" - <<POLICY
path "cozyai-transit/encrypt/$TENANT" { capabilities = ["update"] }
path "cozyai-transit/decrypt/$TENANT" { capabilities = ["update"] }
path "cozyai-transit/rewrap/$TENANT" { capabilities = ["update"] }
POLICY
