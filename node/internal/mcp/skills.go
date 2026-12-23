package mcp

import (
	"context"
	"encoding/json"
)

// Skills over MCP (docs/skills-over-mcp.md). The server joins the companies and
// checks who may read; mm says which ones this computer is registered in.

func mcpCapabilities() object {
	return object{"tools": object{}, "resources": object{}, "extensions": object{"io.modelcontextprotocol/skills": object{}}}
}

const skillsRevision = "2026-07-28"

func skillMethod(method string) bool {
	switch method {
	case "server/discover", "skills/list", "skills/get", "resources/list", "resources/read":
		return true
	}
	return false
}

func skillIdentity() object {
	return object{"io.modelcontextprotocol/serverInfo": object{"name": "mm", "version": "1"}}
}

func (s *Server) skills(ctx context.Context, req request) Reply {
	var p struct{ URI, Cursor string }
	if len(req.Params) > 0 && json.Unmarshal(req.Params, &p) != nil || p.Cursor != "" {
		return rpcError(-32602, "Invalid params")
	}
	companies := s.companies()
	var r Reply
	if len(companies) == 0 && (req.Method == "skills/list" || req.Method == "resources/list") {
		key := map[string]string{"skills/list": "skills", "resources/list": "resources"}[req.Method]
		r = success(object{"resultType": "complete", "ttlMs": 0, "cacheScope": "private", key: []any{}})
	} else {
		var err error
		if r, err = s.Skills(ctx, req.Method, p.URI, companies); err != nil {
			return rpcError(-32603, "Skill catalog unavailable")
		}
	}
	if r.Error != nil {
		return r
	}
	var result object
	if json.Unmarshal(r.Result, &result) != nil || result == nil {
		return rpcError(-32603, "Skill catalog unavailable")
	}
	result["_meta"] = skillIdentity()
	return success(result)
}
