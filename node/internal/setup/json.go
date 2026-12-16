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

func editJSON(before []byte, command, client string) (change, error) {
	entry := struct {
		Type    string    `json:"type,omitempty"`
		Command string    `json:"command"`
		Args    []string  `json:"args"`
		Env     *struct{} `json:"env,omitempty"`
	}{Command: command, Args: []string{"mcp", "--harness", client}}
	if client == "claude-code" {
		entry.Type = "stdio"
		entry.Env = &struct{}{}
	}
	want, err := json.Marshal(entry)
	if err != nil {
		return change{}, err
	}
	c := change{preview: string(renderJSON(want, jsonStyle{multiline: true, indent: "  "}, ""))}
	serversValue := append(append([]byte(`{"megamind":`), want...), '}')
	if len(bytes.TrimSpace(before)) == 0 {
		root := append(append([]byte(`{"mcpServers":`), serversValue...), '}')
		nl := "\n"
		if bytes.Contains(before, []byte("\r\n")) {
			nl = "\r\n"
		}
		c.data = renderJSON(root, jsonStyle{multiline: true, indent: "  ", nl: nl}, "")
		if len(before) == 0 {
			c.data = append(c.data, '\n')
		} else {
			c.data = append(c.data, before...)
		}
		return c, nil
	}
	if !utf8.Valid(before) || !json.Valid(before) {
		return change{}, errors.New("invalid JSON")
	}
	root, err := scanObject(before, 0)
	if err != nil {
		return change{}, err
	}
	rootStyle := styleJSON(before, root, "", "")
	m, exists := root.members["mcpServers"]
	if !exists {
		c.data = insertJSON(before, root, rootStyle, "mcpServers", serversValue)
		return c, nil
	}
	servers, err := scanObject(before[m.start:m.end], m.start)
	if err != nil {
		return change{}, err
	}
	base, ok := lineIndent(before, m.key)
	if !ok {
		base = rootStyle.indent
	}
	style := styleJSON(before, servers, base, rootStyle.indent)
	old, exists := servers.members["megamind"]
	if !exists {
		c.data = insertJSON(before, servers, style, "megamind", want)
		return c, nil
	}
	c.replaced = true
	raw := before[old.start:old.end]
	var prior struct{ Command string }
	_ = json.Unmarshal(raw, &prior)
	c.oldCommand = prior.Command
	var a, b any
	if json.Unmarshal(raw, &a) == nil && json.Unmarshal(want, &b) == nil && reflect.DeepEqual(a, b) {
		c.data = before
		return c, nil
	}
	keyIndent, ok := lineIndent(before, old.key)
	if !ok {
		keyIndent = style.base + style.indent
	}
	if oldObject, err := scanObject(raw, old.start); err == nil && oldObject.multiline {
		style = styleJSON(before, oldObject, keyIndent, style.indent)
	}
	c.data = splice(before, old.start, old.end, renderJSON(want, style, keyIndent))
	return c, nil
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
	want, err := json.Marshal(entry)
	if err != nil {
		return change{}, err
	}
	c := change{preview: string(renderJSON(want, jsonStyle{multiline: true, indent: "  "}, ""))}
	serversValue := append(append([]byte(`{"megamind":`), want...), '}')
	if len(bytes.TrimSpace(before)) == 0 {
		root := append(append([]byte(`{"schema_version":1,"mcp_servers":`), serversValue...), '}')
		c.data = append(renderJSON(root, jsonStyle{multiline: true, indent: "  ", nl: "\n"}, ""), '\n')
		return c, nil
	}
	if !utf8.Valid(before) || !json.Valid(before) {
		return change{}, errors.New("invalid JSON")
	}
	root, err := scanObject(before, 0)
	if err != nil {
		return change{}, err
	}
	if v, ok := root.members["schema_version"]; ok && strings.TrimSpace(string(before[v.start:v.end])) != "1" {
		return change{}, errors.New("unsupported Muse settings schema_version")
	}
	rootStyle := styleJSON(before, root, "", "")
	m, exists := root.members["mcp_servers"]
	if !exists {
		data := insertJSON(before, root, rootStyle, "mcp_servers", serversValue)
		if _, ok := root.members["schema_version"]; !ok {
			if root, err = scanObject(data, 0); err != nil {
				return change{}, err
			}
			data = insertJSON(data, root, styleJSON(data, root, "", ""), "schema_version", []byte("1"))
		}
		c.data = data
		return c, nil
	}
	servers, err := scanObject(before[m.start:m.end], m.start)
	if err != nil {
		return change{}, err
	}
	base, ok := lineIndent(before, m.key)
	if !ok {
		base = rootStyle.indent
	}
	style := styleJSON(before, servers, base, rootStyle.indent)
	old, exists := servers.members["megamind"]
	if !exists {
		c.data = insertJSON(before, servers, style, "megamind", want)
		return c, nil
	}
	var prior, next any
	_ = json.Unmarshal(before[old.start:old.end], &prior)
	_ = json.Unmarshal(want, &next)
	if reflect.DeepEqual(prior, next) {
		c.data = before
		return c, nil
	}
	var p struct{ Command string }
	_ = json.Unmarshal(before[old.start:old.end], &p)
	c.replaced, c.oldCommand = true, p.Command
	c.data = splice(before, old.start, old.end, renderJSON(want, style, base+style.indent))
	return c, nil
}
