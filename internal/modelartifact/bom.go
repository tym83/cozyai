package modelartifact

import (
	"encoding/json"
	"fmt"
)

// BOM renders a CycloneDX 1.6 machine-learning-model component and file hashes.
// Dataset provenance is supplied explicitly; it is never inferred from weights.
func (m Manifest) BOM(name, license string, datasets []string) ([]byte, error) {
	digest, err := m.Digest()
	if err != nil {
		return nil, err
	}
	components := []map[string]any{{"type": "machine-learning-model", "name": name, "bom-ref": digest, "hashes": []map[string]string{{"alg": "SHA-256", "content": digest[7:]}}}}
	if license != "" {
		field := "id"
		if license == "other" {
			field = "name"
		}
		components[0]["licenses"] = []map[string]any{{"license": map[string]string{field: license}}}
	}
	for _, f := range m.Files {
		components = append(components, map[string]any{"type": "file", "name": f.Path, "bom-ref": fmt.Sprintf("%s/%s", digest, f.Path), "hashes": []map[string]string{{"alg": "SHA-256", "content": f.SHA256}}})
	}
	for _, dataset := range datasets {
		components = append(components, map[string]any{"type": "data", "name": dataset})
	}
	return json.Marshal(map[string]any{"bomFormat": "CycloneDX", "specVersion": "1.6", "version": 1, "components": components})
}
