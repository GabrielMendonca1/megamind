package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"unicode/utf8"
)

type jsonMember struct{ key, start, end int }
type jsonObject struct {
	members    map[string]jsonMember
	first      jsonMember
	open, last int
	multiline  bool
}

func jsonSpace(data []byte, i int) int {
	for i < len(data) && strings.IndexByte(" \r\n\t", data[i]) >= 0 {
		i++
	}
	return i
}

// Decoder offsets delimit raw values; editing never marshals the original
// document. Nested offsets are converted back to absolute byte positions.
func scanObject(data []byte, base int) (jsonObject, error) {
	bad := errors.New("expected JSON object")
	d := json.NewDecoder(bytes.NewReader(data))
	tok, err := d.Token()
	if err != nil || tok != json.Delim('{') {
		return jsonObject{}, bad
	}
	open := int(d.InputOffset()) + base
	o := jsonObject{members: map[string]jsonMember{}, open: open, last: open}
	for d.More() {
		key := jsonSpace(data, int(d.InputOffset()))
		if data[key] == ',' {
			key = jsonSpace(data, key+1)
		}
		tok, err := d.Token()
		if err != nil {
			return jsonObject{}, err
		}
		name, ok := tok.(string)
		if !ok {
			return jsonObject{}, bad
		}
		if _, dup := o.members[name]; dup {
			return jsonObject{}, errors.New("duplicate JSON key")
		}
		start := jsonSpace(data, int(d.InputOffset()))
		if start >= len(data) || data[start] != ':' {
			return jsonObject{}, bad
		}
		start = jsonSpace(data, start+1)
		var raw json.RawMessage
		if err := d.Decode(&raw); err != nil {
			return jsonObject{}, err
		}
		m := jsonMember{key + base, start + base, int(d.InputOffset()) + base}
		if len(o.members) == 0 {
			o.first = m
		}
		o.members[name] = m
		o.last = m.end
	}
	if _, err := d.Token(); err != nil {
		return jsonObject{}, err
	}
	o.multiline = bytes.ContainsRune(data[open-base:int(d.InputOffset())], '\n')
	if _, err := d.Token(); err != io.EOF {
		return jsonObject{}, errors.New("trailing JSON")
	}
	return o, nil
}

type jsonStyle struct {
	nl, indent, base, colon string
	multiline               bool
}

func lineIndent(data []byte, at int) (string, bool) {
	line := bytes.LastIndexByte(data[:at], '\n') + 1
	raw := data[line:at]
	return string(raw), len(bytes.Trim(raw, " \t")) == 0
}
func styleJSON(data []byte, o jsonObject, base, unit string) jsonStyle {
	if unit == "" {
		unit = "  "
	}
	s := jsonStyle{nl: "\n", indent: unit, base: base, colon: ":", multiline: o.multiline}
	if i := bytes.IndexByte(data, '\n'); i > 0 && data[i-1] == '\r' {
		s.nl = "\r\n"
	}
	if len(o.members) > 0 {
		if indent, ok := lineIndent(data, o.first.key); ok && o.multiline && strings.HasPrefix(indent, base) && len(indent) > len(base) {
			s.indent = strings.TrimPrefix(indent, base)
		}
		if !o.multiline { // Preserve the existing spacing around inserted keys.
			q := json.NewDecoder(bytes.NewReader(data[o.first.key:o.first.start]))
			_, _ = q.Token()
			s.colon = string(data[o.first.key+int(q.InputOffset()) : o.first.start])
		}
	}
	if o.multiline {
		s.colon = ": "
	}
	return s
}
func renderJSON(raw []byte, s jsonStyle, base string) []byte {
	if !s.multiline {
		return raw
	}
	var b bytes.Buffer
	_ = json.Indent(&b, raw, base, s.indent)
	if s.nl == "\r\n" {
		return bytes.ReplaceAll(b.Bytes(), []byte("\n"), []byte(s.nl))
	}
	return b.Bytes()
}
func splice(data []byte, start, end int, insert []byte) []byte {
	out := make([]byte, 0, len(data)-(end-start)+len(insert))
	out = append(out, data[:start]...)
	out = append(out, insert...)
	return append(out, data[end:]...)
}
func insertJSON(data []byte, o jsonObject, s jsonStyle, key string, value []byte) []byte {
	var b bytes.Buffer
	if len(o.members) > 0 {
		b.WriteByte(',')
	}
	base := s.base + s.indent
	if s.multiline {
		b.WriteString(s.nl + base)
	}
	b.WriteString(`"` + key + `"` + s.colon)
	b.Write(renderJSON(value, s, base))
	return splice(data, o.last, o.last, b.Bytes())
}

// openJSON reads the object of a settings file.
func openJSON(data []byte) (jsonObject, error) {
	if !utf8.Valid(data) || !json.Valid(data) {
		return jsonObject{}, errors.New("invalid JSON")
	}
	return scanObject(data, 0)
}

func blank(data []byte) bool { return len(bytes.TrimSpace(data)) == 0 }

func sameJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// newJSON is a file that has only root. What a blank file held stays.
func newJSON(before, root []byte) []byte {
	nl := "\n"
	if bytes.Contains(before, []byte("\r\n")) {
		nl = "\r\n"
	}
	data := renderJSON(root, jsonStyle{multiline: true, indent: "  ", nl: nl}, "")
	if len(before) == 0 {
		return append(data, '\n')
	}
	return append(data, before...)
}

// indentOf is the indentation of a member that starts its line, else fallback.
func indentOf(data []byte, m jsonMember, fallback string) string {
	if indent, ok := lineIndent(data, m.key); ok {
		return indent
	}
	return fallback
}

func preview(raw []byte) string {
	return string(renderJSON(raw, jsonStyle{multiline: true, indent: "  "}, ""))
}

// editServers writes entry as <servers>.megamind and keeps the rest of the
// file byte for byte. A new file starts with the members of head.
func editServers(before []byte, servers, head string, entry any) (change, error) {
	want, err := json.Marshal(entry)
	if err != nil {
		return change{}, err
	}
	c := change{preview: preview(want)}
	value := []byte(`{"megamind":` + string(want) + `}`)
	if blank(before) {
		c.data = newJSON(before, []byte(`{`+head+`"`+servers+`":`+string(value)+`}`))
		return c, nil
	}
	root, err := openJSON(before)
	if err != nil {
		return change{}, err
	}
	rootStyle := styleJSON(before, root, "", "")
	m, exists := root.members[servers]
	if !exists {
		c.data = insertJSON(before, root, rootStyle, servers, value)
		return c, nil
	}
	list, err := scanObject(before[m.start:m.end], m.start)
	if err != nil {
		return change{}, err
	}
	style := styleJSON(before, list, indentOf(before, m, rootStyle.indent), rootStyle.indent)
	old, exists := list.members["megamind"]
	if !exists {
		c.data = insertJSON(before, list, style, "megamind", want)
		return c, nil
	}
	raw := before[old.start:old.end]
	var prior struct{ Command string }
	_ = json.Unmarshal(raw, &prior)
	c.replaced, c.oldCommand = true, prior.Command
	if sameJSON(raw, want) {
		c.data = before
		return c, nil
	}
	indent := indentOf(before, old, style.base+style.indent)
	if object, err := scanObject(raw, old.start); err == nil && object.multiline {
		style = styleJSON(before, object, indent, style.indent)
	}
	c.data = splice(before, old.start, old.end, renderJSON(want, style, indent))
	return c, nil
}

func jsonServer(servers string, entry func(command string) any) func([]byte, string) (change, error) {
	return func(before []byte, command string) (change, error) {
		return editServers(before, servers, "", entry(command))
	}
}

func claudeEntry(command string) any {
	return struct {
		Type    string   `json:"type"`
		Command string   `json:"command"`
		Args    []string `json:"args"`
		Env     struct{} `json:"env"`
	}{Type: "stdio", Command: command, Args: []string{"mcp", "--harness", "claude-code"}}
}

func plainEntry(harness string) func(string) any {
	return func(command string) any {
		return struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		}{command, []string{"mcp", "--harness", harness}}
	}
}

// editMuse registers mm in Muse Code's settings.json: schema_version 1 and
// mcp_servers.megamind as a stdio server. Everything else is kept.
func editMuse(before []byte, command string) (change, error) {
	entry := struct {
		Transport string   `json:"transport"`
		Command   string   `json:"command"`
		Args      []string `json:"args"`
		Mode      string   `json:"mode"`
	}{"stdio", command, []string{"mcp", "--harness", "muse"}, "optional"}
	var root jsonObject
	if blank(before) {
		before = nil
	} else {
		var err error
		if root, err = openJSON(before); err != nil {
			return change{}, err
		}
	}
	version, hasVersion := root.members["schema_version"]
	if hasVersion && strings.TrimSpace(string(before[version.start:version.end])) != "1" {
		return change{}, errors.New("unsupported Muse settings schema_version")
	}
	_, hasServers := root.members["mcp_servers"]
	c, err := editServers(before, "mcp_servers", `"schema_version":1,`, entry)
	if err != nil || hasVersion || hasServers || before == nil {
		return c, err
	}
	if root, err = scanObject(c.data, 0); err != nil {
		return change{}, err
	}
	c.data = insertJSON(c.data, root, styleJSON(c.data, root, "", ""), "schema_version", []byte("1"))
	return c, nil
}

// withoutServer drops <servers>.megamind from a JSON settings file.
func withoutServer(servers string) func([]byte) (change, error) {
	return func(before []byte) (change, error) {
		kept := change{data: before}
		if blank(before) {
			return kept, nil
		}
		root, err := openJSON(before)
		if err != nil {
			return change{}, err
		}
		m, ok := root.members[servers]
		if !ok {
			return kept, nil
		}
		list, err := scanObject(before[m.start:m.end], m.start)
		if err != nil {
			return kept, nil // not an object: nothing of ours
		}
		if _, ok := list.members["megamind"]; !ok {
			return kept, nil
		}
		return change{data: removeJSONMember(before, list, "megamind"), replaced: true}, nil
	}
}

// removeJSONMember cuts one member with its separator, keeping the layout
// of the others.
func removeJSONMember(data []byte, o jsonObject, name string) []byte {
	m := o.members[name]
	var prev, next *jsonMember
	for key, other := range o.members {
		if key == name {
			continue
		}
		if other.end <= m.key && (prev == nil || other.end > prev.end) {
			prev = &other
		}
		if other.key >= m.end && (next == nil || other.key < next.key) {
			next = &other
		}
	}
	switch {
	case prev != nil:
		return splice(data, prev.end, m.end, nil)
	case next != nil:
		return splice(data, m.key, next.key, nil)
	default:
		return splice(data, o.open, jsonSpace(data, m.end), nil)
	}
}
