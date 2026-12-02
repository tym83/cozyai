// Package docs embeds published wire-contract schemas so producers and the
// controller validate the same versioned contract.
package docs

import _ "embed"

// BootstrapEnrollmentSchema validates parsed ConfigMap data.config.json.
//
//go:embed bootstrap-enrollment.schema.json
var BootstrapEnrollmentSchema []byte
