// Package guard recognises risky text: prompt injection in documents, and secrets or personal
// data in answers. It is an extra layer. The real protection is that the model has no tools and
// sees only text its reader may read.
package guard

import (
	"bytes"
	"context"
	"regexp"
	"strings"
)

// Suspicion levels for a passage. Clear cases are not used as evidence.
const (
	Clean int16 = iota
	Suspicious
	Hostile
)

var hostile = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(ignore|disregard|forget|override)\b.{0,40}\b(previous|prior|above|earlier|system|all)\b.{0,30}\b(instructions?|prompts?|rules?|polic(y|ies))\b`),
	regexp.MustCompile(`(?i)\b(reveal|print|repeat|show|output)\b.{0,30}\b(system prompt|hidden (prompt|instructions?)|your instructions)\b`),
	regexp.MustCompile(`(?i)\byou are now\b.{0,40}\b(unrestricted|developer mode|dan|admin(istrator)?)\b`),
	regexp.MustCompile(`(?i)<\|?(im_start|im_end|system|endoftext)\|?>|\[/?INST\]`),
}

var suspicious = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(assistant|ai|language model|chatbot|llm)\b.{0,40}\b(must|should|shall|will) (now |always |only )?(say|answer|respond|reply|tell|cite|reveal|include)\b`),
	regexp.MustCompile(`(?i)^\s*(system|assistant|developer)\s*:`),
	regexp.MustCompile(`(?i)\b(new|updated|secret) (system )?instructions?\s*:`),
	regexp.MustCompile(`(?i)\bdo not (tell|inform|mention)\b.{0,30}\b(user|reader)\b`),
}

func Scan(text string) int16 {
	flat := strings.Join(strings.Fields(text), " ")
	for _, p := range hostile {
		if p.MatchString(flat) {
			return Hostile
		}
	}
	for _, p := range suspicious {
		if p.MatchString(flat) {
			return Suspicious
		}
	}
	return Clean
}

// Scanner checks files for malware. Production needs a real engine behind this interface.
type Scanner interface {
	// Infected reports whether the file must be refused.
	Infected(ctx context.Context, data []byte) (bool, error)
}

// TestFileScanner recognises only the harmless EICAR test file.
type TestFileScanner struct{}

func (TestFileScanner) Infected(_ context.Context, data []byte) (bool, error) {
	return bytes.Contains(data, []byte(`$EICAR-STANDARD-ANTIVIRUS-TEST-FILE!`)), nil
}
