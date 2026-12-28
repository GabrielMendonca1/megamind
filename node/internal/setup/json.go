package setup

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"
)

type jsonMember struct{ key, colon, start, end int }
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
		colon := int(d.InputOffset()) + base
		var raw json.RawMessage
		if err := d.Decode(&raw); err != nil {
			return jsonObject{}, err
		}
		end := int(d.InputOffset()) + base
		m := jsonMember{key + base, colon, end - len(raw), end}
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

func styleJSON(data []byte, o jsonObject, base, unit string) jsonStyle {
	s := jsonStyle{nl: "\n", indent: cmp.Or(unit, "  "), base: base, colon: ":", multiline: o.multiline}
	if i := bytes.IndexByte(data, '\n'); i > 0 && data[i-1] == '\r' {
		s.nl = "\r\n"
	}
	if o.multiline {
		s.colon = ": "
		if len(o.members) > 0 {
			indent := indentOf(data, o.first, "")
			if extra, ok := strings.CutPrefix(indent, base); ok && extra != "" {
				s.indent = extra
			}
		}
	} else if len(o.members) > 0 { // Preserve spacing around inserted keys.
		s.colon = string(data[o.first.colon:o.first.start])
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
	return slices.Concat(data[:start], insert, data[end:])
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
	line := bytes.LastIndexByte(data[:m.key], '\n') + 1
	indent := data[line:m.key]
	if len(bytes.Trim(indent, " \t")) > 0 {
		return fallback
	}
	return string(indent)
}

func preview(raw []byte) string {
	return string(renderJSON(raw, jsonStyle{multiline: true, indent: "  "}, ""))
}

// The order and presence of fields in each client's entry are significant
// for newly written settings. Only Claude gets an explicit empty env.
type serverEntry struct {
	Type      string    `json:"type,omitempty"`
	Transport string    `json:"transport,omitempty"`
	Command   string    `json:"command"`
	Args      []string  `json:"args"`
	Env       *struct{} `json:"env,omitempty"`
	Mode      string    `json:"mode,omitempty"`
}

func jsonServer(harness string) func([]byte, string) (change, error) {
	return func(before []byte, command string) (change, error) {
		return editServers(before, harness, command)
	}
}

// editServers writes the megamind entry and keeps the rest of the file
// byte for byte. Muse uses a different server key and settings schema.
func editServers(before []byte, harness, command string) (change, error) {
	servers, head := "mcpServers", ""
	entry := serverEntry{Command: command, Args: []string{"mcp", "--harness", harness}}
	switch harness {
	case "claude-code":
		entry.Type, entry.Env = "stdio", &struct{}{}
	case "muse":
		servers, head = "mcp_servers", `"schema_version":1,`
		entry.Transport, entry.Mode = "stdio", "optional"
		if blank(before) {
			before = nil
		}
	}
	want, _ := json.Marshal(entry) // only strings and an optional empty object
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
	version, hasVersion := root.members["schema_version"]
	if harness == "muse" && hasVersion && strings.TrimSpace(string(before[version.start:version.end])) != "1" {
		return change{}, errors.New("unsupported Muse settings schema_version")
	}
	rootStyle := styleJSON(before, root, "", "")
	m, exists := root.members[servers]
	if !exists {
		c.data = insertJSON(before, root, rootStyle, servers, value)
		if harness == "muse" && !hasVersion {
			root, err = scanObject(c.data, 0)
			if err != nil {
				return change{}, err
			}
			c.data = insertJSON(c.data, root, styleJSON(c.data, root, "", ""), "schema_version", []byte("1"))
		}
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
	if len(o.members) == 1 {
		return splice(data, o.open, jsonSpace(data, m.end), nil)
	}
	if m.key == o.first.key {
		comma := jsonSpace(data, m.end)
		return splice(data, m.key, jsonSpace(data, comma+1), nil)
	}
	// In a parsed object the last comma before any non-first key is
	// its separator. Preserve the whitespace after the removed value.
	comma := bytes.LastIndexByte(data[:m.key], ',')
	prevEnd := len(bytes.TrimRight(data[:comma], " \t\r\n"))
	return splice(data, prevEnd, m.end, nil)
}
