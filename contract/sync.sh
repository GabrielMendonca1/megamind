#!/bin/sh
# Copies the one MCP tool catalog (contract/mcp-tools.json) into the modules
# that embed it. Tests in node and server fail when a copy differs.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
cp "$here/mcp-tools.json" "$here/../node/internal/mcp/catalog.json"
cp "$here/mcp-tools.json" "$here/../server/internal/megamind/mcp_catalog.json"
