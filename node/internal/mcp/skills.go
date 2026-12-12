package mcp

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/url"
	"slices"
	"strings"
)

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

// Probe the authenticated hub, not a cache keyed just by slug (an account can
// switch). Older hubs still serve tools but have no discoverable skills.
func (s *Server) hasSkills(ctx context.Context, c string) (bool, Reply) {
	r, err := s.Hub(ctx, c, "initialize", object{"protocolVersion": protocolCurrent, "clientInfo": object{"name": "mm", "version": "1"}, "capabilities": object{}})
	if err != nil {
		return false, rpcError(-32603, "Skill catalog unavailable")
	}
	if r.Error != nil {
		return false, r
	}
	var init struct {
		Capabilities struct {
			Resources  map[string]any
			Extensions map[string]map[string]any
		}
	}
	if json.Unmarshal(r.Result, &init) != nil {
		return false, rpcError(-32603, "Invalid hub declaration")
	}
	return init.Capabilities.Resources != nil && init.Capabilities.Extensions["io.modelcontextprotocol/skills"] != nil, Reply{}
}
func skillEnvelope(key string, v any) Reply {
	return success(object{"resultType": "complete", "ttlMs": 0, "cacheScope": "private", "_meta": skillIdentity(), key: v})
}

type routedSkill struct {
	URI       string          `json:"uri"`
	Front     json.RawMessage `json:"frontmatter"`
	Resources []struct {
		URI    string `json:"uri"`
		Size   int    `json:"size"`
		Digest string `json:"digest"`
	} `json:"resources"`
	Company string `json:"company"`
}

// Accept only canonical skill URIs. Never resolve an authority on the network:
// the first segment is looked up exclusively in the enrolled company list.
func skillParts(uri string) (host, path string, ok bool) {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "skill" || u.Host == "" || u.User != nil || strings.ContainsAny(u.Host, ":%[]") || !strings.HasPrefix(u.Path, "/") {
		return
	}
	p := strings.TrimPrefix(u.Path, "/")
	if p == "." || !fs.ValidPath(p) || strings.ContainsAny(p, "\\\x00") || (&url.URL{Scheme: "skill", Host: u.Host, Path: u.Path}).String() != uri {
		return
	}
	return u.Host, strings.TrimPrefix(uri, "skill://"+u.Host+"/"), true
}
func (e *routedSkill) label(company string) bool {
	name, p, ok := skillParts(e.URI)
	if !ok || p != "SKILL.md" || e.Resources == nil {
		return false
	}
	var f struct{ Name, Description string }
	if json.Unmarshal(e.Front, &f) != nil || f.Name != name || f.Description == "" {
		return false
	}
	prefix := "skill://" + company + "/"
	root := false
	for i := range e.Resources {
		file := &e.Resources[i]
		h, _, ok := skillParts(file.URI)
		if !ok || h != name {
			return false
		}
		root = root || file.URI == e.URI
		file.URI = prefix + strings.TrimPrefix(file.URI, "skill://")
	}
	e.URI = prefix + strings.TrimPrefix(e.URI, "skill://")
	e.Company = company
	return root
}
func (s *Server) skills(ctx context.Context, req request) Reply {
	invalid := rpcError(-32602, "Invalid params")
	failed := rpcError(-32603, "Skill catalog unavailable")
	var p struct{ URI, Cursor string }
	if len(req.Params) > 0 && json.Unmarshal(req.Params, &p) != nil || p.Cursor != "" {
		return invalid
	}
	companies := s.companies()
	if req.Method == "skills/list" || req.Method == "resources/list" {
		entries := []routedSkill{}
		resources := []object{}
		for _, c := range companies {
			enabled, problem := s.hasSkills(ctx, c)
			if problem.Error != nil {
				return problem
			}
			if !enabled {
				continue
			}
			r, err := s.Hub(ctx, c, "skills/list", object{})
			if err != nil {
				return failed
			}
			if r.Error != nil {
				var e struct{ Code int }
				if json.Unmarshal(r.Error, &e) == nil && e.Code == -32601 {
					continue
				}
				return r
			}
			var page struct {
				Skills     []routedSkill
				NextCursor string
			}
			if json.Unmarshal(r.Result, &page) != nil || page.Skills == nil || page.NextCursor != "" {
				return failed
			}
			for _, entry := range page.Skills {
				if !entry.label(c) {
					return failed
				}
				if req.Method == "skills/list" {
					entries = append(entries, entry)
				} else {
					var f struct{ Name, Description string }
					_ = json.Unmarshal(entry.Front, &f)
					resources = append(resources, object{"uri": entry.URI, "name": f.Name, "description": f.Description, "mimeType": "text/markdown"})
				}
			}
		}
		if req.Method == "skills/list" {
			return skillEnvelope("skills", entries)
		}
		return skillEnvelope("resources", resources)
	}
	company, rest, ok := skillParts(p.URI)
	if !ok || !slices.Contains(companies, company) {
		return invalid
	}
	up := "skill://" + rest
	_, file, ok := skillParts(up)
	if !ok || req.Method == "skills/get" && file != "SKILL.md" {
		return invalid
	}
	enabled, problem := s.hasSkills(ctx, company)
	if problem.Error != nil {
		return problem
	}
	if !enabled {
		return invalid
	}
	r, err := s.Hub(ctx, company, req.Method, object{"uri": up})
	if err != nil {
		return failed
	}
	if r.Error != nil {
		return r
	}
	if req.Method == "skills/get" {
		var v struct{ Skill routedSkill }
		if json.Unmarshal(r.Result, &v) != nil || v.Skill.URI != up || !v.Skill.label(company) {
			return failed
		}
		return skillEnvelope("skill", v.Skill)
	}
	var v struct{ Contents []map[string]json.RawMessage }
	if json.Unmarshal(r.Result, &v) != nil || len(v.Contents) != 1 {
		return failed
	}
	var uri string
	if json.Unmarshal(v.Contents[0]["uri"], &uri) != nil || uri != up {
		return failed
	}
	v.Contents[0]["uri"] = raw(p.URI)
	return skillEnvelope("contents", v.Contents)
}
