# Service token: key material is never exportable. Use a dedicated transit mount
# or prefix for this platform. Content reads still require approved API access.
path "transit/keys/cozyai-*" {
  capabilities = ["create", "update"]
}
path "transit/encrypt/cozyai-*" {
  capabilities = ["update"]
}
path "transit/hmac/cozyai-*" {
  capabilities = ["update"]
}
path "transit/decrypt/cozyai-*" {
  capabilities = ["update"]
}
