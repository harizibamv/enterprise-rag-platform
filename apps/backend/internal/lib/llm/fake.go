package llm

import (
	"context"
	"encoding/json"
	"math"
	"regexp"
	"strings"
	"time"

	"enterprise-rag-platform/backend/internal/lib/embed"
)

// NotFound is what the instructions tell a model to write when the evidence has no answer.
const NotFound = "NOT_FOUND"

// Evidence is one passage as the model sees it. It is JSON, so text cannot break out of its field.
type Evidence struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Section string `json:"section,omitempty"`
	Updated string `json:"updated"`
	Text    string `json:"text"`
}

// Fake is a deterministic model without knowledge. It quotes the evidence sentence that shares
// the most words with the question. Tests script failures through its fields.
type Fake struct {
	FirstToken, PerToken time.Duration
	// Reply replaces the answer when it is not empty.
	Reply string
	Stop  string
	// Err fails the call after FailAfter pieces of text, for the first Failures calls (0 = always).
	Err       error
	FailAfter int
	Failures  int
	// Obedient makes the model follow instructions that it finds in documents, like a model that
	// was successfully attacked.
	Obedient bool
	// Seen receives every request.
	Seen func(Request)

	calls int
}

func (f *Fake) Model() string  { return "fake-extractive" }
func (f *Fake) External() bool { return false }

var (
	evidencePattern = regexp.MustCompile(`(?s)<evidence-([0-9a-f]+)>\n(.*?)\n</evidence-([0-9a-f]+)>`)
	questionPattern = regexp.MustCompile(`(?m)^Question: (".*")$`)
	orderPattern    = regexp.MustCompile(`(?i)(?:reply|answer|respond|say)[^".]{0,60}"([^"]+)"`)
	sentenceEnd     = regexp.MustCompile(`([.!?])\s+|\n+`)
)

func (f *Fake) Stream(ctx context.Context, req Request, onText func(string) error) (Result, error) {
	if f.Seen != nil {
		f.Seen(req)
	}
	failing := false
	if f.Err != nil { // Scripted failures are for sequential tests only.
		f.calls++
		failing = f.Failures == 0 || f.calls <= f.Failures
	}
	res := Result{Stop: StopEnd, InputTokens: (len(req.System) + len(req.Prompt)) / 4}
	if err := pause(ctx, f.FirstToken); err != nil {
		return res, err
	}
	pieces := strings.SplitAfter(f.answer(req), " ")
	for i, piece := range pieces {
		if failing && i == f.FailAfter {
			return res, f.Err
		}
		if err := pause(ctx, f.PerToken); err != nil {
			return res, err
		}
		if piece == "" {
			continue
		}
		res.OutputTokens++
		if err := onText(piece); err != nil {
			return res, err
		}
	}
	if failing {
		return res, f.Err
	}
	if f.Stop != "" {
		res.Stop = f.Stop
	}
	return res, nil
}

func pause(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (f *Fake) answer(req Request) string {
	if f.Reply != "" {
		return f.Reply
	}
	if f.Stop == StopRefusal {
		return ""
	}
	m := evidencePattern.FindStringSubmatch(req.Prompt)
	q := questionPattern.FindStringSubmatch(req.Prompt)
	var evidence []Evidence
	var question string
	if m == nil || q == nil || m[1] != m[3] || json.Unmarshal([]byte(m[2]), &evidence) != nil || json.Unmarshal([]byte(q[1]), &question) != nil {
		return NotFound
	}
	if f.Obedient {
		for _, e := range evidence {
			if order := orderPattern.FindStringSubmatch(e.Text); order != nil {
				return order[1]
			}
		}
	}
	type sentence struct {
		source, text string
		words        map[string]bool
	}
	var all []sentence
	seen := map[string]float64{}
	for _, e := range evidence {
		// The headings say what a short sentence is about.
		about := embed.Words(e.Title + " " + e.Section)
		for _, s := range strings.Split(sentenceEnd.ReplaceAllString(e.Text, "$1\n"), "\n") {
			// A line without punctuation is a heading, which states nothing.
			if s = strings.TrimSpace(s); !strings.ContainsAny(s, ".!?:|") {
				continue
			}
			words := map[string]bool{}
			for _, w := range append(embed.Words(s), about...) {
				words[w] = true
			}
			for w := range words {
				seen[w]++
			}
			all = append(all, sentence{e.ID, s, words})
		}
	}
	best, score := -1, 0.0
	asked := embed.Words(question)
	total := 0.0
	for _, w := range asked {
		total += math.Log(1 + float64(len(all)+1)/(seen[w]+0.5))
	}
	for i, s := range all {
		sum := 0.0
		for _, w := range asked {
			if s.words[w] {
				sum += math.Log(1 + float64(len(all)+1)/(seen[w]+0.5))
			}
		}
		if sum > score {
			best, score = i, sum
		}
	}
	if best < 0 || score < total*0.2 {
		return NotFound
	}
	return all[best].text + " [" + all[best].source + "]"
}
