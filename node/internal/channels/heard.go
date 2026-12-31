package channels

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Heard is what a session was shown of chats and emails, to notice when it
// repeats it. It is only in memory. A paraphrase goes through: no rule finds one.
type Heard struct {
	names, words, addresses, quotes, numbers map[string]bool // words: of the name of a person
}

const (
	heardWords  = 6 // in a row
	heardDigits = 7 // in a row: a phone number, also without its country or area
)

func NewHeard() *Heard {
	return &Heard{map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}}
}

var (
	heardAddress = regexp.MustCompile(`[^\s<>()"',;:]+@[^\s<>()"',;:]+`)
	decimal      = regexp.MustCompile(`(\d)[.,](\d)`) // one word
	heardDate    = regexp.MustCompile(`\b(?:(?:19|20)\d\d[-/.](?:0?[1-9]|1[0-2])[-/.](?:[12]\d|3[01]|0?[1-9])|(?:[12]\d|3[01]|0?[1-9])[-/.](?:[12]\d|3[01]|0?[1-9])[-/.](?:19|20)\d\d)`)
)

// Words in names that name nobody: products mm knows, titles, and what a sender
// that is no person is called ("The Shop Team").
var noNames = plainWords("GitHub WhatsApp Gmail Google Megamind Agent Claude Mr Mrs Dr da de dos the and for from via team support sales info news noreply reply")

// Add takes a page before the session sees it. known are words that are no
// secret in a name: the ids of the projects and of the company.
func (h *Heard) Add(p Page, known ...string) {
	known = append(plainWords(strings.Join(known, " ")), noNames...)
	for _, it := range p.Items {
		who, _, _ := strings.Cut(it.From, "<")
		h.name(it.Name, it.person, known)
		h.name(who, !strings.Contains(who, "@"), known) // an address is compared whole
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

func (h *Heard) name(name string, person bool, known []string) {
	words := plainWords(name)
	plain := strings.Join(words, " ")
	secret := slices.DeleteFunc(slices.Clone(words), func(w string) bool { return slices.Contains(known, w) })
	// Shorter than three letters it is in every other sentence.
	if len(plain) < 3 || len(secret) == 0 || !strings.ContainsFunc(plain, unicode.IsLetter) {
		return
	}
	h.names[plain] = true
	for _, w := range secret {
		if person && utf8.RuneCountInString(w) >= 3 {
			h.words[w] = true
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
	named := slices.ContainsFunc(spelled(text), func(w string) bool {
		first, _ := utf8.DecodeRuneInString(w)
		return unicode.IsUpper(first) && h.words[strings.ToLower(w)]
	})
	switch {
	case has(h.addresses) || some(h.numbers, digitsInARow(text)):
		return "a phone number or an email address"
	case named:
		return "a person's name"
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

// plainWords are the words without case, accents and punctuation.
func plainWords(text string) []string {
	words := spelled(text)
	for i := range words {
		words[i] = strings.ToLower(words[i])
	}
	return words
}

// spelled are the words with their case, without accents and punctuation. Where a
// language has no spaces each letter is one.
func spelled(text string) []string {
	var b strings.Builder
	for _, r := range decimal.ReplaceAllString(text, "$1$2") {
		small := unicode.ToLower(r)
		if plain, ok := accents[small]; ok {
			if small = plain; unicode.IsUpper(r) {
				small = unicode.ToUpper(plain)
			}
			r = small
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
