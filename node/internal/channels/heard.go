package channels

import (
	"regexp"
	"strings"
	"unicode"
)

// Heard is what a session was shown of chats and emails, to notice when it
// repeats it. It is only in memory. A paraphrase goes through: no rule finds one.
type Heard struct {
	names, addresses, quotes, numbers map[string]bool
}

const (
	heardWords  = 6 // in a row
	heardDigits = 7 // in a row: a phone number, also without its country or area
)

func NewHeard() *Heard {
	return &Heard{map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}}
}

var (
	heardAddress = regexp.MustCompile(`[^\s<>()"',;:]+@[^\s<>()"',;:]+`)
	decimal      = regexp.MustCompile(`(\d)[.,](\d)`) // one word
	heardDate    = regexp.MustCompile(`\b(?:(?:19|20)\d\d[-/.](?:0?[1-9]|1[0-2])[-/.](?:[12]\d|3[01]|0?[1-9])|(?:[12]\d|3[01]|0?[1-9])[-/.](?:[12]\d|3[01]|0?[1-9])[-/.](?:19|20)\d\d)`)
)

// Add takes a page before the session sees it. known are words that are no
// secret as the name of a chat: the ids of the projects.
func (h *Heard) Add(p Page, known []string) {
	for _, it := range p.Items {
		who, _, _ := strings.Cut(it.From, "<")
		for _, name := range []string{it.Name, who} {
			plain := strings.Join(plainWords(name), " ")
			// Shorter than three letters it is in every other sentence.
			ordinary := len(plain) < 3 || !strings.ContainsFunc(plain, unicode.IsLetter)
			for _, id := range known {
				ordinary = ordinary || plain == strings.Join(plainWords(id), " ")
			}
			if !ordinary {
				h.names[plain] = true
			}
		}
		for _, text := range []string{it.Name, it.From, it.Subject, it.Quote} {
			for _, address := range heardAddress.FindAllString(text, -1) {
				h.addresses[strings.Join(plainWords(address), " ")] = true
			}
			for _, quote := range inARow(plainWords(text)) {
				h.quotes[quote] = true
			}
			for _, number := range digitsInARow(text) {
				h.numbers[number] = true
			}
		}
	}
}

// In says what of it is in text, never the words themselves, or "".
func (h *Heard) In(text string) string {
	words := plainWords(text)
	all := " " + strings.Join(words, " ") + " "
	has := func(known map[string]bool) bool {
		for one := range known {
			if strings.Contains(all, " "+one+" ") {
				return true
			}
		}
		return false
	}
	some := func(known map[string]bool, found []string) bool {
		for _, one := range found {
			if known[one] {
				return true
			}
		}
		return false
	}
	switch {
	case has(h.addresses) || some(h.numbers, digitsInARow(text)):
		return "a phone number or an email address"
	case has(h.names):
		return "the name of a chat or of somebody who wrote"
	case some(h.quotes, inARow(words)):
		return "a quote"
	}
	return ""
}

func inARow(words []string) (out []string) {
	for i := heardWords; i <= len(words); i++ {
		out = append(out, strings.Join(words[i-heardWords:i], " "))
	}
	return out
}

// digitsInARow are the parts of each number, however it is written. A date is
// none, and neither are numbers on two lines or with a comma between them.
func digitsInARow(text string) (out []string) {
	number, gap := []rune{}, 0
	for _, r := range heardDate.ReplaceAllString(text, "x") {
		switch {
		case r >= '0' && r <= '9':
			gap = 0
			if number = append(number, r); len(number) >= heardDigits {
				out = append(out, string(number[len(number)-heardDigits:]))
			}
		case strings.ContainsRune(" ().-/+\u00a0\u2010\u2011\u2013", r) && gap < 3:
			gap++
		default:
			number, gap = number[:0], 0
		}
	}
	return out
}

// Accents that are part of a letter; the others are marks of their own.
var accents = func() map[rune]rune {
	out := map[rune]rune{}
	for plain, letters := range map[rune]string{'a': "àáâãäåāăą", 'c': "çćĉċč", 'd': "ďđ", 'e': "èéêëēĕėęě", 'g': "ĝğġģ", 'h': "ĥħ", 'i': "ìíîïĩīĭįı", 'j': "ĵ", 'k': "ķ",
		'l': "ĺļľŀł", 'n': "ñńņň", 'o': "òóôõöøōŏő", 'r': "ŕŗř", 's': "śŝşšș", 't': "ţťŧț", 'u': "ùúûüũūŭůűų", 'w': "ŵ", 'y': "ýÿŷ", 'z': "źżž"} {
		for _, r := range letters {
			out[r] = plain
		}
	}
	return out
}()

// plainWords are the words without case, accents and punctuation. Where a
// language has no spaces each letter is one.
func plainWords(text string) []string {
	var b strings.Builder
	for _, r := range decimal.ReplaceAllString(text, "$1$2") {
		r = unicode.ToLower(r)
		if plain, ok := accents[r]; ok {
			r = plain
		}
		switch {
		case unicode.In(r, unicode.Mn, unicode.Cf):
		case unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai):
			b.WriteString(" " + string(r) + " ")
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		default:
			b.WriteByte(' ')
		}
	}
	return strings.Fields(b.String())
}
