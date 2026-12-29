package mcp

import (
	_ "embed"
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

// catalog.json is a copy of contract/mcp-tools.json, the one Megamind MCP
// tool catalog that mm and the hubs serve (TestCatalogMatchesContract keeps
// the copy exact). mm serves every tool: the local ones on this computer and
// the company ones through the hubs that list them for this device.
//
//go:embed catalog.json
var catalogJSON []byte

type toolDef struct {
	Name         string   `json:"name"`
	Group        string   `json:"group"`
	Toolsets     []string `json:"toolsets"`
	Serves       []string `json:"serves"`
	CompanyProps []string `json:"company_props"`
	MMProps      []string `json:"mm_props"`
	AttachProps  []string `json:"attach_props"`
	Feature      string   `json:"feature"`
	Description  string   `json:"description"`
	InputSchema  object   `json:"inputSchema"`
	Annotations  object   `json:"annotations"`
}

func (d *toolDef) local() bool   { return slices.Contains(d.Serves, "local") }
func (d *toolDef) company() bool { return slices.Contains(d.Serves, "company") }

var catalog = func() []*toolDef {
	var c struct {
		Tools []*toolDef `json:"tools"`
	}
	if err := json.Unmarshal(catalogJSON, &c); err != nil {
		panic("catalog.json: " + err.Error())
	}
	return c.Tools
}()

func definition(name string) *toolDef {
	for _, d := range catalog {
		if d.Name == name {
			return d
		}
	}
	return nil
}

// Toolsets a client may ask for (?toolsets= or --toolsets).
var toolsets = []string{"read", "write", "sessions", "board", "spaces"}

// caller is one MCP connection: the session it acts for (stdio binds it,
// HTTP passes ?session=) and the narrowing it asked for.
type caller struct {
	session        string
	channels       *ChannelSession
	mayAskChannels bool
	readOnly       bool
	toolsets       map[string]bool // nil: every toolset
	// bound: list as for a bound connection even without session (an
	// aliased call names its session in its own arguments).
	bound bool
	// A tools/call needs only its own schema. Empty for the full listing.
	onlyTool string
}

// view is what one caller sees: the listed tools, each with its schema.
type view struct {
	tools     []object
	channels  *ChannelSession
	schemas   map[string]object
	companies []string
	// hub: the tool also runs on the companies (a hub listed it).
	hub map[string]bool
	// unbound: every tool takes session_id (withSessionArg).
	unbound bool
}

// schema copies only the maps a listing edits. The catalog and nested
// property definitions are shared read-only between concurrent requests.
func (d *toolDef) schema(omit []string) object {
	schema := maps.Clone(d.InputSchema)
	props := maps.Clone(asObject(schema["properties"]))
	for _, key := range d.AttachProps {
		delete(props, key)
	}
	for _, key := range omit {
		delete(props, key)
	}
	schema["properties"] = props
	return schema
}

func (d *toolDef) describe(schema object) object {
	return object{"name": d.Name, "description": d.Description, "inputSchema": schema, "annotations": d.Annotations}
}

// toolView builds the list for c: local tools always, company tools when a
// connected hub lists them for this device (role and features decide there),
// then the caller's own narrowing.
func toolView(c caller, companies []string, hubListed map[string]bool) view {
	v := view{channels: c.channels, schemas: map[string]object{}, companies: companies, hub: map[string]bool{}}
	for _, d := range catalog {
		if c.onlyTool != "" && d.Name != c.onlyTool {
			continue
		}
		if d.Name == "read_channels" && !c.mayAskChannels {
			continue
		}
		if d.Feature == "attach" {
			continue // the personal agents' file upload: mm never offers it
		}
		company := d.company() && len(companies) > 0 && hubListed[d.Name]
		if !d.local() && !company {
			continue
		}
		if c.readOnly && d.Group != "read" {
			continue
		}
		if c.toolsets != nil && !slices.ContainsFunc(d.Toolsets, func(t string) bool { return c.toolsets[t] }) {
			continue
		}
		var omit []string
		if !company {
			omit = d.CompanyProps
		}
		schema := d.schema(omit)
		props := asObject(schema["properties"])
		if !company || len(companies) < 2 {
			delete(props, "company")
		} else if choice := asObject(props["company"]); choice != nil {
			choice = maps.Clone(choice)
			choice["enum"] = stringsToAny(companies)
			props["company"] = choice
		}
		v.schemas[d.Name] = schema
		v.hub[d.Name] = company
		v.tools = append(v.tools, d.describe(schema))
	}
	return v
}

func (v view) listed(name string) bool { _, ok := v.schemas[name]; return ok }

// instructions describe the listed tools only, under 600 characters.
func (v view) instructions() string {
	parts := []string{"Megamind connects agent sessions on this computer"}
	if len(v.companies) > 0 {
		parts[0] += " and in your companies (" + strings.Join(v.companies, ", ") + ")"
	}
	if v.unbound {
		parts[0] += ". This connection is not bound to a session: pass session_id (your session UUID) on every call."
	} else {
		parts[0] += ". This connection is your session: never pass session ids."
	}
	if v.listed("get_status") {
		parts = append(parts, "Start with get_status; list_sessions shows who you can address.")
	}
	if v.listed("send_message") {
		parts = append(parts, "send_message takes a session id or label from list_sessions"+map[bool]string{true: ", @person, @team, #channel or board (the company board and its teams)", false: ""}[len(v.companies) > 0]+".")
	}
	if v.listed("read_inbox") {
		parts = append(parts, "read_inbox returns what was sent to you; pass its cursor back to mark the page delivered.")
	}
	if v.listed("start_session") {
		line := "start_session opens a helper"
		if v.listed("wait_for") {
			line += "; wait_for waits for it"
		}
		if v.listed("stop_session") {
			line += "; stop_session closes it"
		}
		parts = append(parts, line+".")
	}
	if v.listed("claim_area") {
		parts = append(parts, "Claim shared paths with claim_area before editing.")
	}
	if !v.listed("send_message") {
		parts = append(parts, "This connection is read-only.")
	}
	return strings.Join(parts, " ")
}

// CompanyTools is the hub subset of the catalog, as a hub lists it (tests
// and fixtures use it to stand in for a hub).
//
// lint:testonly the fake hub lists these
func CompanyTools() []object {
	out := []object{}
	for _, d := range catalog {
		if !d.company() || d.Feature == "attach" {
			continue // a device is never offered the personal agents' file upload
		}
		out = append(out, d.describe(d.schema(d.MMProps)))
	}
	return out
}

// Known reports whether name is a catalog tool.
//
// lint:testonly tests of texts look for names that are no tool
func Known(name string) bool { return definition(name) != nil }
