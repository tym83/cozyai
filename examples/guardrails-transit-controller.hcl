# Separate controller token. No plaintext decryption or encryption privileges.
path "transit/keys/cozyai-*" {
  # The suffix glob also covers /config; OpenBao globs cannot occur mid-path.
  capabilities = ["read", "update", "delete"]
}
