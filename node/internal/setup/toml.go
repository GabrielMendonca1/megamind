package setup

import (
	"bytes"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// This is a conservative TOML statement reader, not a serializer. It only
// needs enough syntax to find table boundaries without interpreting their
// contents or treating a string/comment as a header. Unrecognized input is
// refused rather than edited.
type tomlScan struct {
	text string
	pos  int
}

func (p *tomlScan) at(s string) bool { return strings.HasPrefix(p.text[p.pos:], s) }
func (p *tomlScan) take(s string) bool {
	if !p.at(s) {
		return false
	}
	p.pos += len(s)
	return true
}
func (p *tomlScan) space() {
	for p.take(" ") || p.take("\t") {
	}
}
func (p *tomlScan) comment() {
	if !p.at("#") {
		return
	}
	for p.pos < len(p.text) && !p.at("\r") && !p.at("\n") {
		p.pos++
	}
}
func (p *tomlScan) nl() bool { return p.take("\r\n") || p.take("\n") }
func (p *tomlScan) arraySpace() {
	for {
		p.space()
		p.comment()
		if !p.nl() {
			return
		}
	}
}

// quoted consumes a string and returns its decoded value for keys and for
// reporting the prior command. Multiline strings are only allowed as values.
func (p *tomlScan) quoted(multi bool) (string, bool) {
	if p.pos == len(p.text) {
		return "", false
	}
	q := p.text[p.pos : p.pos+1]
	if q != "'" && q != "\"" {
		return "", false
	}
	start := p.pos
	p.pos++
	triple := multi && p.take(q+q)
	for p.pos < len(p.text) {
		if triple && p.take(q+q+q) {
			for range 2 {
				if !p.take(q) {
					break
				}
			}
			return "", true
		}
		if !triple && p.take(q) {
			raw := p.text[start:p.pos]
			if q == "'" || !strings.Contains(raw, `\`) {
				return raw[1 : len(raw)-1], true
			}
			v, err := strconv.Unquote(raw)
			return v, err == nil
		}
		ch := p.text[p.pos]
		p.pos++
		// scanTOML has already rejected stray controls and bare CRs.
		if !triple && (ch == '\r' || ch == '\n') {
			return "", false
		}
		if q == "\"" && ch == '\\' {
			if p.pos == len(p.text) {
				return "", false
			}
			if triple && (p.at("\r") || p.at("\n") || p.at(" ") || p.at("\t")) {
				p.space()
				if !p.nl() {
					return "", false
				}
				continue
			}
			// TOML's basic escapes are a subset of Go's. In particular,
			// don't accept octal, hex, or Go's extra control escapes.
			if !strings.ContainsRune(`"\btnfruU`, rune(p.text[p.pos])) {
				return "", false
			}
			_, _, rest, err := strconv.UnquoteChar(p.text[p.pos-1:], '"')
			if err != nil {
				return "", false
			}
			p.pos = len(p.text) - len(rest)
		}
	}
	return "", false
}
func bareKey(ch byte) bool {
	return ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_' || ch == '-'
}
func (p *tomlScan) key() ([]string, bool) {
	var path []string
	for {
		p.space()
		var k string
		if p.at("\"") || p.at("'") {
			var ok bool
			k, ok = p.quoted(false)
			if !ok {
				return nil, false
			}
		} else {
			start := p.pos
			for p.pos < len(p.text) && bareKey(p.text[p.pos]) {
				p.pos++
			}
			if start == p.pos {
				return nil, false
			}
			k = p.text[start:p.pos]
		}
		path = append(path, k)
		p.space()
		if !p.take(".") {
			return path, true
		}
	}
}

var tomlScalar = regexp.MustCompile(`^(?:true|false|[+-]?(?:inf|nan)|[+-]?(?:0|[1-9](?:_?[0-9])*)(?:\.[0-9](?:_?[0-9])*)?(?:[eE][+-]?[0-9](?:_?[0-9])*)?|0x[0-9a-fA-F](?:_?[0-9a-fA-F])*|0o[0-7](?:_?[0-7])*|0b[01](?:_?[01])*|(?:[0-9]{4}-[0-9]{2}-[0-9]{2}(?:[Tt ])?)?(?:[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]+)?(?:[Zz]|[+-][0-9]{2}:[0-9]{2})?)|[0-9]{4}-[0-9]{2}-[0-9]{2})$`)

func (p *tomlScan) value(depth int) bool {
	if depth > 128 {
		return false
	}
	p.space()
	switch {
	case p.at("\"") || p.at("'"):
		_, ok := p.quoted(true)
		return ok
	case p.take("["):
		for {
			p.arraySpace()
			if p.take("]") { // empty or trailing comma
				return true
			}
			if !p.value(depth + 1) {
				return false
			}
			p.arraySpace()
			if p.take("]") {
				return true
			}
			if !p.take(",") {
				return false
			}
		}
	case p.take("{"):
		var inline tomlKey
		p.space()
		if p.take("}") {
			return true
		}
		for {
			key, ok := p.key()
			if !ok || !inline.setValue(key) || !p.take("=") || !p.value(depth+1) {
				return false
			}
			p.space()
			if p.take("}") {
				return true
			}
			if !p.take(",") {
				return false
			}
		}
	default:
		start := p.pos
		for p.pos < len(p.text) && !strings.ContainsRune(",]}#\r\n", rune(p.text[p.pos])) {
			p.pos++
		}
		return validTOMLScalar(strings.Trim(p.text[start:p.pos], " \t"))
	}
}

// Keep each path component separately. A quoted key can contain dots or
// even a NUL; no separator or escaping convention is needed for lookup.
type tomlKey struct {
	children                     map[string]*tomlKey
	defined, value, dottedParent bool
	arrayCount                   int
}

func (k *tomlKey) child(name string) *tomlKey {
	if k.children == nil {
		k.children = make(map[string]*tomlKey)
	}
	if k.children[name] == nil {
		k.children[name] = new(tomlKey)
	}
	return k.children[name]
}

// Both inline tables and statements forbid overwriting a dotted key's
// parents and reusing a value or explicit table as a key.
func (k *tomlKey) setValue(path []string) bool {
	for i, part := range path {
		k = k.child(part)
		if k.value || k.defined || k.arrayCount > 0 {
			return false
		}
		if i < len(path)-1 {
			k.dottedParent = true
		}
	}
	if k.dottedParent {
		return false
	}
	k.value = true
	return true
}

func validTOMLScalar(raw string) bool {
	if !tomlScalar.MatchString(raw) {
		return false
	}
	switch raw {
	case "true", "false", "inf", "+inf", "-inf", "nan", "+nan", "-nan":
		return true
	}
	if strings.Contains(raw, ":") || (len(raw) == 10 && raw[4] == '-' && raw[7] == '-') {
		stamp := strings.NewReplacer("t", "T", " ", "T", "z", "Z").Replace(raw)
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "15:04:05", "2006-01-02"} {
			if _, err := time.Parse(layout, stamp); err == nil {
				return true
			}
		}
		return false
	}
	// The syntax check above excludes legacy leading-zero octal, so
	// ParseInt can infer the radix and read separators directly.
	if !strings.HasPrefix(raw, "0x") && strings.ContainsAny(raw, ".eE") {
		_, err := strconv.ParseFloat(raw, 64)
		return err == nil
	}
	_, err := strconv.ParseInt(raw, 0, 64)
	return err == nil
}

// Each owned block includes leading trivia of the next table after its
// last setting. The editor replaces only the settings, not those comments.
type tomlBlock struct {
	start, end, lastStatement int
}

// editTOML writes the megamind table.
func editTOML(before []byte, command string) (change, error) {
	return replaceTOML(before, &command)
}

func removeTOML(before []byte) (change, error) {
	return replaceTOML(before, nil)
}

func replaceTOML(before []byte, command *string) (change, error) {
	text := string(before)
	blocks, c, err := scanTOML(text)
	if err != nil {
		return change{}, err
	}
	nl := tomlLineBreak(text)
	if command != nil {
		quoted, err := quoteTOMLPath(*command)
		if err != nil {
			return change{}, err
		}
		c.preview = strings.Join([]string{
			"[mcp_servers.megamind]",
			"command = " + quoted,
			`args = ["mcp", "--harness", "codex"]`,
			`env_vars = ["HOME", "USERPROFILE", "MEGAMIND_HOME"]`,
			"",
		}, nl)
	}
	if !c.replaced {
		if command == nil {
			return change{data: before}, nil
		}
		if strings.TrimSpace(text) == "" {
			text = ""
		} else if !strings.HasSuffix(text, "\n") {
			text += nl
		}
		if text != "" && !strings.HasSuffix(text, nl+nl) {
			text += nl
		}
		c.data = []byte(text + c.preview)
		return c, nil
	}
	var out bytes.Buffer
	pos := 0
	for i, block := range blocks {
		out.Write(before[pos:block.start])
		if i == 0 { // once, even when there are subtables
			out.WriteString(c.preview)
		}
		// On removal keep comments leading into the next table, but
		// not blank lines that merely separated it from the old entry.
		trivia := before[block.lastStatement:block.end]
		if command != nil || !blank(trivia) {
			out.Write(trivia)
		}
		pos = block.end
	}
	out.Write(before[pos:])
	c.data = out.Bytes()
	for command == nil && bytes.HasSuffix(c.data, []byte(nl+nl)) {
		c.data = c.data[:len(c.data)-len(nl)]
	}
	return c, nil
}

func tomlLineBreak(text string) string {
	if n := strings.Index(text, "\n"); n > 0 && text[n-1] == '\r' {
		return "\r\n"
	}
	return "\n"
}

// scanTOML finds the tables of a file. The change says whether one is mm's
// and the command it had.
func scanTOML(text string) (blocks []tomlBlock, c change, err error) {
	bad := errors.New("unsupported or invalid TOML")
	if !utf8.ValidString(text) {
		return nil, c, bad
	}
	for i, b := range text {
		switch b {
		case '\r':
			if i+1 == len(text) || text[i+1] != '\n' {
				return nil, c, bad
			}
		case '\n', '\t':
		default:
			if b < 0x20 || b == 0x7f {
				return nil, c, bad
			}
		}
	}
	p := tomlScan{text: text}
	var active *tomlBlock
	var rootPath []string
	var root tomlKey
	table := &root
	owned := func(keys []string) bool { return len(keys) >= 2 && keys[0] == "mcp_servers" && keys[1] == "megamind" }
	for p.pos < len(text) {
		start := p.pos
		p.space()
		if p.pos == len(text) {
			break
		}
		if p.at("#") || p.at("\n") || p.at("\r") {
			p.comment()
			p.nl() // bare CRs were rejected above; a final comment may end at EOF
			continue
		}
		if p.take("[") {
			if active != nil {
				active.end = start
				active = nil
			}
			array := p.take("[")
			path, ok := p.key()
			if !ok || !p.take("]") || (array && !p.take("]")) {
				return nil, c, bad
			}
			// A top-level server array is not the table the editor manages.
			if array && (owned(path) || (len(path) == 1 && path[0] == "mcp_servers")) {
				return nil, c, bad
			}
			table = &root
			for i, component := range path {
				table = table.child(component)
				if table.value {
					return nil, c, bad
				}
				if i == len(path)-1 {
					if table.defined || table.dottedParent || (!array && table.arrayCount > 0) {
						return nil, c, bad
					}
					if array {
						table.arrayCount++
					} else {
						table.defined = true
					}
				}
				if table.arrayCount > 0 {
					// Subtables belong to the most recent array element.
					table = table.child("\x00" + strconv.Itoa(table.arrayCount))
				}
			}
			rootPath = path
			if owned(path) {
				blocks = append(blocks, tomlBlock{start: start, end: len(text)})
				active = &blocks[len(blocks)-1]
				c.replaced = true
			}
		} else {
			key, ok := p.key()
			if !ok || !p.take("=") {
				return nil, c, bad
			}
			p.space()
			startValue := p.pos
			// Refuse alternate inline/dotted definitions of the managed entry; the
			// line editor cannot replace those without rewriting another key.
			inlineServers := len(rootPath) == 0 && len(key) == 1 && key[0] == "mcp_servers"
			if inlineServers || (active == nil && owned(append(rootPath, key...))) {
				return nil, c, bad
			}
			if !table.setValue(key) || !p.value(0) {
				return nil, c, bad
			}
			if active != nil && len(rootPath) == 2 && len(key) == 1 && key[0] == "command" {
				prior := tomlScan{text: text[startValue:p.pos]}
				c.oldCommand, _ = prior.quoted(false)
			}
		}
		p.space()
		p.comment()
		if p.pos < len(text) && !p.nl() {
			return nil, c, bad
		}
		if active != nil {
			active.lastStatement = p.pos
		}
	}
	return blocks, c, nil
}

func quoteTOMLPath(path string) (string, error) {
	if strings.IndexFunc(path, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
		return "", errors.New("invalid command path")
	}
	// A Windows path is a literal wherever possible; fall back to a basic
	// string when the filename itself contains an apostrophe.
	if strings.Contains(path, `\`) {
		if !strings.Contains(path, "'") {
			return "'" + path + "'", nil
		}
		if !strings.Contains(path, "'''") {
			return "'''" + path + "'''", nil
		}
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(path) + `"`, nil
}
