package guard

import (
	"regexp"
	"strings"
)

const (
	// Redacted replaces a sensitive value.
	Redacted = "[removed]"
	// A longer unbroken run is released, so that a hostile answer cannot hold back the stream.
	maxHeld = 256
)

var (
	secrets = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{16,}|sk_live_[A-Za-z0-9]{10,}|AKIA[0-9A-Z]{16}|gh[pousr]_[A-Za-z0-9]{20,}|xox[abprs]-[A-Za-z0-9-]{10,}|eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,})`)
	digits  = regexp.MustCompile(`\b[0-9](?:[ -]?[0-9]){11,18}\b`)
	// What may still grow into one of the values above: the last word, or a row of digit groups.
	unfinished = regexp.MustCompile(`(?:[0-9][0-9 -]*|[A-Za-z0-9_.+/=-]+|-+[A-Z -]*)$`)
	keyEnd     = regexp.MustCompile(`-----END [A-Z ]+-----`)
)

const keyStart = "-----BEGIN"

// Redactor removes secrets, card numbers and national ID numbers from streamed text. It holds back
// only the last word.
type Redactor struct {
	held    string
	inKey   bool
	Removed int
}

func (r *Redactor) Write(s string) string {
	r.held += s
	if r.inKey {
		at := keyEnd.FindStringIndex(r.held)
		if at == nil {
			r.held = r.held[max(0, len(r.held)-maxHeld):]
			return ""
		}
		r.held, r.inKey = r.held[at[1]:], false
	}
	if at := strings.Index(r.held, keyStart); at >= 0 {
		before := r.clean(r.held[:at])
		r.held, r.inKey = r.held[at:], true
		r.Removed++
		return before + Redacted + r.Write("")
	}
	cut := len(r.held)
	if at := unfinished.FindStringIndex(r.held); at != nil {
		start := at[0]
		// A row of digits can begin inside a word. Never cut a word, because it may be a secret.
		for start > 0 && inWord(r.held[start-1]) {
			start--
		}
		if cut-start <= maxHeld {
			cut = start
		}
	}
	out := r.held[:cut]
	r.held = r.held[cut:]
	return r.clean(out)
}

func inWord(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || strings.IndexByte("_.+/=-", c) >= 0
}

// Close returns the rest.
func (r *Redactor) Close() string {
	if r.inKey {
		return ""
	}
	out := r.clean(r.held)
	r.held = ""
	return out
}

func (r *Redactor) clean(s string) string {
	s = secrets.ReplaceAllStringFunc(s, func(string) string { r.Removed++; return Redacted })
	return digits.ReplaceAllStringFunc(s, func(m string) string {
		n := strings.Map(func(c rune) rune {
			if c < '0' || c > '9' {
				return -1
			}
			return c
		}, m)
		// 12 digits: a national ID when its check digit is right. 13 to 19 digits: a payment card.
		if len(n) == 12 && verhoeff(n) || len(n) >= 13 && luhn(n) {
			r.Removed++
			return Redacted
		}
		return m
	})
}

func luhn(n string) bool {
	sum := 0
	for i := range len(n) {
		d := int(n[len(n)-1-i] - '0')
		if i%2 == 1 {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return sum%10 == 0
}

var (
	verhoeffD = [10]string{"0123456789", "1234067895", "2340178956", "3401289567", "4012395678", "5987604321", "6598710432", "7659821043", "8765932104", "9876543210"}
	verhoeffP = [8]string{"0123456789", "1576283094", "5803796142", "8916043527", "9453126870", "4286573901", "2793806415", "7046913258"}
)

func verhoeff(n string) bool {
	c := 0
	for i := range len(n) {
		c = int(verhoeffD[c][verhoeffP[i%8][n[len(n)-1-i]-'0']-'0'] - '0')
	}
	return c == 0
}
