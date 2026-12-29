package service

import (
	"regexp"
	"strings"
)

var (
	marker     = regexp.MustCompile(`(?i)^\[ ?S[0-9]{1,3}(?: ?[,;] ?S[0-9]{1,3})* ?\]$`)
	markerHead = regexp.MustCompile(`(?i)^\[ ?(?:S(?:[0-9]{1,3}(?: ?(?:[,;] ?(?:S(?:[0-9]{1,3})?)?)?)*)?)?$`)
	sourceID   = regexp.MustCompile(`(?i)S([0-9]{1,3})`)
)

// maxMarker bounds how much text can wait for a closing bracket.
const maxMarker = 80

// citationFilter lets a marker such as [S2] through only when S2 was in the context (R2). It works
// while the answer streams, so an invented citation is never sent.
type citationFilter struct {
	known    map[string]bool // S1, S2, …
	held     string
	Used     []string
	Invented int
}

func (f *citationFilter) Write(s string) string {
	var out strings.Builder
	for _, r := range s {
		if f.held == "" {
			if r == '[' {
				f.held = "["
			} else {
				out.WriteRune(r)
			}
			continue
		}
		next := f.held + string(r)
		switch {
		case marker.MatchString(next):
			out.WriteString(f.resolve(next))
			f.held = ""
		case len(next) <= maxMarker && markerHead.MatchString(next):
			f.held = next
		case r == '[':
			out.WriteString(f.held)
			f.held = "["
		default:
			out.WriteString(next)
			f.held = ""
		}
	}
	return out.String()
}

// Close returns text that only looked like the start of a marker.
func (f *citationFilter) Close() string {
	rest := f.held
	f.held = ""
	if sourceID.MatchString(rest) { // Half a citation proves nothing.
		f.Invented++
		return ""
	}
	return rest
}

func (f *citationFilter) resolve(m string) string {
	var out strings.Builder
	for _, id := range sourceID.FindAllStringSubmatch(m, -1) {
		name := "S" + strings.TrimLeft(id[1], "0")
		if !f.known[name] {
			f.Invented++
			continue
		}
		out.WriteString("[" + name + "]")
		seen := false
		for _, u := range f.Used {
			seen = seen || u == name
		}
		if !seen {
			f.Used = append(f.Used, name)
		}
	}
	return out.String()
}
