package mcp

import "megamind/node/internal/labels"

// hubLabel is mm's ready label line for one hub inbox item.
func hubLabel(item map[string]any, company string) (string, string, bool) {
	return labels.Hub(item, company)
}
