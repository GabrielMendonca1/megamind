// Package redact removes credentials from the text of a session before it is
// stored or shown anywhere but in that session. mm and the server have the same
// file, and each cleans what it takes in and what it gives out: an older client
// removes less, and what it sent may be stored already.
//
// It is for session text alone. It removes more than the check that refuses a
// message (secret_detected), because here a word too many costs little.
package redact

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Mark replaces a credential.
const Mark = "[REDACTED]"

// Older Agents wrote this mark over part of a credential: the scheme of an
// Authorization header or the BEGIN line of a key, with the secret after it.
const oldMark = `\[redacted\]`

const (
	keyName = `[A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`
	gap     = `(?:\s|\\r|\\n)` // also inside a JSON string
	base64  = `[A-Za-z0-9+/=]`
	quote   = `(?:\\*["'])?` // of a name or a value, also in JSON inside a string
	// The value of a name: quoted, up to its closing quote, or one word.
	value  = `(?:"[^"\r\n]{6,}"?|'[^'\r\n]{6,}'?|\\+"[^"\r\n]{6,}"?|[^\s"',;&]{6,})`
	assign = `[\\"'*>\]` + "`" + `]{0,5}\s*(?::=|=+|:|>)[*` + "`" + `]{0,3}\s*` // also **name:** and <name>
)

type rule struct {
	find *regexp.Regexp
	put  string
	// when, if set, says whether the match is a credential.
	when func(string) bool
}

var rules = []rule{
	// A private key: whole, cut at its end, or cut at its beginning.
	{find: regexp.MustCompile(`(?s)-----BEGIN ` + keyName + `.*?(?:-----END ` + keyName + `|\z)`), put: Mark},
	{find: regexp.MustCompile(`(?:` + oldMark + gap + `*)?(?:` + base64 + `+` + gap + `+)*` + base64 + `*` + gap + `*-----END ` + keyName), put: Mark},
	{find: regexp.MustCompile(oldMark + `(?:` + gap + `+` + base64 + `{32,})+(?:` + gap + `+` + base64 + `*[0-9+/=]` + base64 + `*)?`), put: Mark},
	{find: regexp.MustCompile(base64 + `{20,}(?:` + gap + `+` + base64 + `{20,})*(?:` + gap + `+` + base64 + `*[0-9+/=]` + base64 + `*)?`), put: Mark, when: keyBody},
	// What an older Agent left after its mark: a token, or the rest of a quoted value.
	{find: regexp.MustCompile(oldMark + `[ \t]*[^\s"'` + "`" + `]{6,}`), put: Mark, when: func(s string) bool { return tokenLike(s[len("[redacted]"):]) }},
	{find: regexp.MustCompile(oldMark + `[^"'\r\n]{1,80}["']($|[^A-Za-z])`), put: Mark + `$1`},
	// Headers: the whole line.
	{find: regexp.MustCompile(`(?i)\b((?:proxy-)?authorization)` + quote + `\s*[:=][^\r\n]+`), put: `$1: ` + Mark},
	{find: regexp.MustCompile(`(?i)\b((?:set-)?cookie)` + quote + `\s*[:=]\s*` + quote + `[^\s;="']+=[^\r\n]+`), put: `$1: ` + Mark},
	{find: regexp.MustCompile(`(?i)\b(bearer|basic)\s+[a-z0-9_.~+/=-]{8,}`), put: `$1 ` + Mark, when: func(s string) bool { return tokenLike(s[len("basic"):]) }},
	// In an address, before the names below. Without the "=": a server refuses
	// a text with ?token=anything, also when the value is gone.
	{find: regexp.MustCompile(`(?i)([?&](?:access_token|auth|client_secret|credential|key|password|secret|sig|signature|token|x-amz-signature))=[^&#\s"']+`), put: `${1} ` + Mark},
	// Named values, also PREFIX_TOKEN= and "client_secret": "…".
	{find: regexp.MustCompile(`(?i)([\w-]*(?:api[_-]?key|access[_-]?key|private[_-]?key|secret|token|senha|password|passwd|pwd|_key)` + assign + `)` + value), put: `${1}` + Mark},
	{find: regexp.MustCompile(`(?i)((?:senha|password|passwd|pwd)` + assign + quote + `)[^\s"',;&\\]{4,}`), put: `${1}` + Mark, when: func(s string) bool { return strings.ContainsAny(s, "0123456789") }},
	{find: regexp.MustCompile(`(?i)(\bkey` + assign + quote + `)[a-z0-9_./+=-]{16,}`), put: `${1}` + Mark},
	// The last @ before the path: a password may have one.
	{find: regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^\s/@]*:[^\s/]+@`), put: `${1}` + Mark + `@`},
	// Known shapes.
	{find: regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9_]{16,}|github_pat_[A-Za-z0-9_]{20,}|sk-[A-Za-z0-9_-]{16,}|(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{10,}|whsec_[A-Za-z0-9+/=]{16,}|glpat-[A-Za-z0-9_-]{16,}|npm_[A-Za-z0-9]{20,}|(?:AKIA|ASIA)[A-Z0-9]{12,}|AIza[A-Za-z0-9_-]{20,}|xox[a-z]-[A-Za-z0-9-]{8,}|eyJ[A-Za-z0-9_-]{6,}\.[A-Za-z0-9_-]{6,}\.[A-Za-z0-9_-]{6,})`), put: Mark},
}

// Text is text without the credentials in it. Doing it again changes nothing.
func Text(text string) string {
	out := apply(text)
	if !encoded.MatchString(out) {
		return out
	}
	// Written for an address: what shows a credential once it is decoded goes,
	// the word alone, or everything if the words are only one together.
	out = encodedWord.ReplaceAllStringFunc(out, func(word string) string {
		if hides(word) {
			return Mark
		}
		return word
	})
	if hides(out) {
		return Mark
	}
	return out
}

var (
	encoded     = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)
	encodedWord = regexp.MustCompile(`\S*%[0-9A-Fa-f]{2}\S*`)
)

// hides says whether text shows a credential when it is decoded, up to three
// times. A % that encodes nothing stays, as in "100% sure".
func hides(text string) bool {
	for range 3 {
		plain := encoded.ReplaceAllStringFunc(text, func(code string) string {
			n, _ := strconv.ParseUint(code[1:], 16, 8)
			return string([]byte{byte(n)})
		})
		if plain == text {
			return false
		}
		for _, read := range []string{plain, strings.ReplaceAll(plain, "+", " ")} { // + is a space in a query
			if apply(read) != read {
				return true
			}
		}
		text = plain
	}
	return false
}

func apply(text string) string {
	for _, r := range rules {
		text = r.find.ReplaceAllStringFunc(text, func(found string) string {
			if r.when != nil && !r.when(found) {
				return found
			}
			clean := r.find.ReplaceAllString(found, r.put)
			if words(clean) == words(found) {
				return found // nothing but a mark was there
			}
			return clean
		})
	}
	return text
}

// words is what a text says besides its marks and the signs around a value.
func words(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || strings.ContainsRune("\"'`\\:=@?&,;.(){}[]", r) {
			return -1
		}
		return r
	}, strings.ReplaceAll(s, Mark, ""))
}

// tokenLike: long, or with digits or capitals inside. "basic authentication"
// and "the bearer of" are words.
func tokenLike(s string) bool {
	s = strings.TrimSpace(s)
	return len(s) >= 24 || strings.ContainsAny(s, "0123456789") || strings.ContainsAny(s[min(1, len(s)):], "ABCDEFGHIJKLMNOPQRSTUVWXYZ")
}

// keyBody: lines of base64 with 60 characters or more between them; not a
// path, a hash in hex, words or a ruler.
func keyBody(s string) bool {
	return len(s) >= 60 && strings.ContainsAny(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") && strings.ContainsAny(s, "ghijklmnopqrstuvwxyz") &&
		strings.ContainsAny(s, "0123456789") && strings.Count(s, "/")*16 <= len(s)+16
}
