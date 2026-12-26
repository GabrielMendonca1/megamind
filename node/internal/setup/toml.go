package setup

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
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
			if q == "'" {
				return raw[1 : len(raw)-1], true
			}
			if !strings.Contains(raw, `\`) {
				return raw[1 : len(raw)-1], true
			}
			v, err := strconv.Unquote(raw)
			return v, err == nil
		}
		ch := p.text[p.pos]
		p.pos++
		if (!triple && (ch == '\r' || ch == '\n')) || (ch < 32 && ch != '\t' && ch != '\r' && ch != '\n') || ch == 127 {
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
			esc := p.text[p.pos]
			p.pos++
			if esc == 'u' || esc == 'U' {
				n := 4
				if esc == 'U' {
					n = 8
				}
				if n > len(p.text)-p.pos {
					return "", false
				}
				v, err := strconv.ParseUint(p.text[p.pos:p.pos+n], 16, 32)
				if err != nil || v > utf8.MaxRune || (v >= 0xd800 && v <= 0xdfff) {
					return "", false
				}
				p.pos += n
			} else if !strings.ContainsRune(`"\btnfr`, rune(esc)) {
				return "", false
			}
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
		p.arraySpace()
		if p.take("]") {
			return true
		}
		for {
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
			p.arraySpace()
			if p.take("]") {
				return true
			}
		}
	case p.take("{"):
		values, parents := map[string]bool{}, map[string]bool{}
		p.space()
		if p.take("}") {
			return true
		}
		for {
			key, ok := p.key()
			if !ok || !rememberInlineKey(key, values, parents) || !p.take("=") || !p.value(depth+1) {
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

func rememberInlineKey(path []string, values, parents map[string]bool) bool {
	for i := range path {
		id := tomlKeyID(path[:i+1])
		if values[id] {
			return false
		}
		if i == len(path)-1 {
			if parents[id] {
				return false
			}
			values[id] = true
		} else {
			parents[id] = true
		}
	}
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
	clean := strings.ReplaceAll(raw, "_", "")
	base := 10
	switch {
	case strings.HasPrefix(clean, "0x"):
		base = 16
	case strings.HasPrefix(clean, "0o"):
		base = 8
	case strings.HasPrefix(clean, "0b"):
		base = 2
	}
	if base != 10 {
		clean = clean[2:]
	} else if strings.ContainsAny(clean, ".eE") {
		_, err := strconv.ParseFloat(clean, 64)
		return err == nil
	}
	_, err := strconv.ParseInt(clean, base, 64)
	return err == nil
}

func tomlKeyID(path []string) string { raw, _ := json.Marshal(path); return string(raw) }

type tomlBlock struct {
	start, end, lastStatement int
	owned                     bool
}

// editTOML writes the megamind table.
func editTOML(before []byte, command string) (change, error) {
	blocks, c, err := scanTOML(before)
	if err != nil {
		return change{}, err
	}
	quotedPath, err := quoteTOMLPath(command)
	if err != nil {
		return change{}, err
	}
	text := string(before)
	nl := tomlLineBreak(text)
	entry := strings.Join([]string{"[mcp_servers.megamind]", "command = " + quotedPath, `args = ["mcp", "--harness", "codex"]`, `env_vars = ["HOME", "USERPROFILE", "MEGAMIND_HOME"]`, ""}, nl)
	c.preview = entry
	if !c.replaced {
		if strings.TrimSpace(text) == "" {
			text = ""
		} else if !strings.HasSuffix(text, "\n") {
			text += nl
		}
		if text != "" && !strings.HasSuffix(text, nl+nl) {
			text += nl
		}
		c.data = []byte(text + entry)
		return c, nil
	}
	var out strings.Builder
	pos := 0
	for _, block := range blocks {
		if !block.owned {
			continue
		}
		out.WriteString(text[pos:block.start] + entry)
		entry = "" // once
		// Comments and blank lines after the last setting lead into the
		// next table, even if its header follows with no blank separator.
		out.WriteString(text[block.lastStatement:block.end])
		pos = block.end
	}
	c.data = []byte(out.String() + text[pos:])
	return c, nil
}

// removeTOML removes the megamind table.
func removeTOML(before []byte) (change, error) {
	blocks, c, err := scanTOML(before)
	if err != nil {
		return change{}, err
	}
	if !c.replaced {
		return change{data: before}, nil
	}
	text := string(before)
	var out strings.Builder
	pos := 0
	for _, block := range blocks {
		if !block.owned {
			continue
		}
		out.WriteString(text[pos:block.start])
		// Keep comments leading into the next table; blank lines
		// already separate it.
		if trivia := text[block.lastStatement:block.end]; strings.TrimSpace(trivia) != "" {
			out.WriteString(trivia)
		}
		pos = block.end
	}
	left := out.String() + text[pos:]
	for nl := tomlLineBreak(text); strings.HasSuffix(left, nl+nl); {
		left = strings.TrimSuffix(left, nl)
	}
	c.data = []byte(left)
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
func scanTOML(before []byte) (blocks []tomlBlock, c change, err error) {
	bad := errors.New("unsupported or invalid TOML")
	if !utf8.Valid(before) {
		return nil, c, bad
	}
	for i, b := range before {
		switch b {
		case '\r':
			if i+1 == len(before) || before[i+1] != '\n' {
				return nil, c, bad
			}
		case '\n', '\t':
		default:
			if b < 0x20 || b == 0x7f {
				return nil, c, bad
			}
		}
	}
	text := string(before)
	p := tomlScan{text: text}
	var active *tomlBlock
	var rootPath []string
	seenTables := map[string]bool{}
	arrayCount := map[string]int{}
	seenValues := map[string]bool{}
	dottedParents := map[string]bool{}
	var indexedRoot []string
	owned := func(keys []string) bool { return len(keys) >= 2 && keys[0] == "mcp_servers" && keys[1] == "megamind" }
	for p.pos < len(text) {
		start := p.pos
		p.space()
		if p.pos == len(text) {
			break
		}
		if p.at("#") || p.at("\n") || p.at("\r") {
			p.comment()
			if p.pos < len(text) && !p.nl() {
				return nil, c, bad
			}

			continue
		}
		if p.take("[") {
			if active != nil {
				active.end = start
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
			indexedRoot = nil
			for i, component := range path {
				indexedRoot = append(indexedRoot, component)
				id := tomlKeyID(indexedRoot)
				if seenValues[id] {
					return nil, c, bad
				}
				if i == len(path)-1 {
					if seenTables[id] || dottedParents[id] || (!array && arrayCount[id] > 0) {
						return nil, c, bad
					}
					if array {
						arrayCount[id]++
					} else {
						seenTables[id] = true
					}
				}
				if n := arrayCount[id]; n > 0 {
					indexedRoot = append(indexedRoot, "\x00"+strconv.Itoa(n))
				}
			}
			rootPath = path
			blocks = append(blocks, tomlBlock{start: start, end: len(text), owned: owned(path)})
			active = &blocks[len(blocks)-1]
			if active.owned {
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
			if !owned(rootPath) && (owned(append(slices.Clone(rootPath), key...)) || (len(rootPath) == 0 && key[0] == "mcp_servers" && len(key) == 1)) {
				return nil, c, bad
			}
			path := slices.Clone(indexedRoot)
			for i, component := range key {
				path = append(path, component)
				id := tomlKeyID(path)
				if seenValues[id] || seenTables[id] || arrayCount[id] > 0 {
					return nil, c, bad
				}
				if i == len(key)-1 {
					if dottedParents[id] {
						return nil, c, bad
					}
					seenValues[id] = true
				} else {
					dottedParents[id] = true
				}
			}
			if !p.value(0) {
				return nil, c, bad
			}
			if owned(rootPath) && len(rootPath) == 2 && len(key) == 1 && key[0] == "command" {
				prior := tomlScan{text: text[startValue:p.pos]}
				c.oldCommand, _ = prior.quoted(false)
			}
		}
		p.space()
		p.comment()
		if p.pos < len(text) && !p.nl() {
			return nil, c, bad
		}
		if active != nil && active.owned {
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
