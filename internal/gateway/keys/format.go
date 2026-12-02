package keys

import "github.com/tym83/cozyai/internal/keymaterial"

const KeyPrefix = keymaterial.KeyPrefix

var Generate = keymaterial.Generate
var Parse = keymaterial.Parse
var DisplayPrefix = keymaterial.DisplayPrefix
var ErrMalformed = keymaterial.ErrMalformed
