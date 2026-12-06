package workbench

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

//go:embed notebook/hub.py
var notebookHub string

//go:embed notebook/client.py
var notebookClient string

func notebookGatewayHook(tenant, gateway, host string, groups []string) string {
	data, _ := json.Marshal(map[string]any{"tenant": tenant, "gateway": gateway, "public_hub": "https://" + host, "allowed_groups": groups})
	return notebookHub + fmt.Sprintf("\nimport json\ninstall_gateway(c, **json.loads(%q))\n", string(data))
}
