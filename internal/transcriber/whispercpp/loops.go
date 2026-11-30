package whispercpp

import (
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"transcriber/internal/transcriber"
)

// Whisper conditions each 30 s window on the text it has just written, so one
// bad window can make it repeat a sentence for minutes while the real speech
// underneath is lost. Measured against Mediabanken transcripts this was the
// largest single error source for large-v3, and it was not songs: it was
// mostly interpreted testimonies, where a foreign-language speaker under a
// forced --language no makes whisper fall back on its last Norwegian line.
//
// A run with such a loop is redone without the rolling context, and each
// looping span takes whichever run repeats less there.
const (
	loopNGram      = 4    // words per phrase compared
	loopMinRepeats = 4    // a phrase this often within loopWindowSec is a loop
	loopWindowSec  = 60.0 // natural speech rarely repeats a 4-word phrase 4 times in a minute
	loopPadSec     = 1.0
	// collapseMaxGram is the longest phrase collapseRuns looks for.
	collapseMaxGram = 12
	// whisper keeps at most n_text_ctx/2 = 224 prompt tokens for every
	// released model size.
	maxPromptTokens = 224
)

type span struct{ Start, End float64 }

type normWord struct {
	key        string
	start, end float64
}

func normalize(s string) string {
	return strings.ToLower(strings.TrimFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}))
}

// segWords is a segment's words with times; segments without word timing get
// their text split over the segment's bounds.
func segWords(s transcriber.Segment) []transcriber.Word {
	if len(s.Words) > 0 {
		return s.Words
	}
	var out []transcriber.Word
	for f := range strings.FieldsSeq(s.Text) {
		out = append(out, transcriber.Word{Text: f, Start: s.Start, End: s.End})
	}
	return out
}

func normWords(segs []transcriber.Segment) []normWord {
	var out []normWord
	for _, s := range segs {
		for _, w := range segWords(s) {
			if k := normalize(w.Text); k != "" {
				out = append(out, normWord{key: k, start: w.Start, end: w.End})
			}
		}
	}
	return out
}

func ngramKey(ws []normWord) string {
	keys := make([]string, len(ws))
	for i, w := range ws {
		keys[i] = w.key
	}
	return strings.Join(keys, " ")
}

// detectLoops returns the merged spans where a phrase repeats like a loop.
func detectLoops(segs []transcriber.Segment) []span {
	ws := normWords(segs)
	occ := map[string][]int{}
	var spans []span
	for i := 0; i+loopNGram <= len(ws); i++ {
		key := ngramKey(ws[i : i+loopNGram])
		o := append(occ[key], i)
		for len(o) > 0 && ws[i].start-ws[o[0]].start > loopWindowSec {
			o = o[1:]
		}
		occ[key] = o
		if len(o) >= loopMinRepeats {
			spans = append(spans, span{ws[o[0]].start - loopPadSec, ws[i+loopNGram-1].end + loopPadSec})
		}
	}
	return mergeSpans(spans)
}

func mergeSpans(spans []span) []span {
	if len(spans) == 0 {
		return nil
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].Start < spans[j].Start })
	out := []span{spans[0]}
	for _, s := range spans[1:] {
		last := &out[len(out)-1]
		if s.Start <= last.End {
			last.End = max(last.End, s.End)
			continue
		}
		out = append(out, s)
	}
	return out
}

func (sp span) contains(s transcriber.Segment) bool {
	mid := (s.Start + s.End) / 2
	return mid >= sp.Start && mid <= sp.End
}

func segmentsIn(segs []transcriber.Segment, sp span) []transcriber.Segment {
	var out []transcriber.Segment
	for _, s := range segs {
		if sp.contains(s) {
			out = append(out, s)
		}
	}
	return out
}

// loopScore is how often the most repeated phrase occurs; 1 means no repeats.
func loopScore(segs []transcriber.Segment) int {
	ws := normWords(segs)
	counts := map[string]int{}
	best := 0
	for i := 0; i+loopNGram <= len(ws); i++ {
		k := ngramKey(ws[i : i+loopNGram])
		counts[k]++
		best = max(best, counts[k])
	}
	return best
}

// splice replaces each span of orig with retry's segments there when the retry
// repeats itself less in that span.
func splice(orig, retry []transcriber.Segment, spans []span) []transcriber.Segment {
	out := orig
	for _, sp := range spans {
		alt := segmentsIn(retry, sp)
		if loopScore(alt) >= loopScore(segmentsIn(out, sp)) {
			continue
		}
		kept := make([]transcriber.Segment, 0, len(out))
		for _, s := range out {
			if !sp.contains(s) {
				kept = append(kept, s)
			}
		}
		out = append(kept, alt...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Start < out[j].Start })
	return out
}

// collapseLoops is the last resort for loops the retry did not fix: inside the
// spans it drops segments that repeat one of the few before them, and phrases
// repeated three or more times in a row within a segment.
func collapseLoops(segs []transcriber.Segment, spans []span) []transcriber.Segment {
	const lookback = 3
	out := make([]transcriber.Segment, 0, len(segs))
	var recent []string
	for _, s := range segs {
		in := false
		for _, sp := range spans {
			if sp.contains(s) {
				in = true
				break
			}
		}
		if !in {
			out = append(out, s)
			recent = recent[:0]
			continue
		}
		s, ok := collapseSegment(s)
		if !ok {
			continue
		}
		key := normText(s.Text)
		if slices.Contains(recent, key) {
			continue
		}
		out = append(out, s)
		recent = append(recent, key)
		if len(recent) > lookback {
			recent = recent[1:]
		}
	}
	return out
}

func normText(text string) string {
	var keys []string
	for f := range strings.FieldsSeq(text) {
		if k := normalize(f); k != "" {
			keys = append(keys, k)
		}
	}
	return strings.Join(keys, " ")
}

// collapseSegment removes in-segment repeat runs; ok is false when nothing is left.
func collapseSegment(s transcriber.Segment) (transcriber.Segment, bool) {
	words := segWords(s)
	keep := collapseRuns(words)
	if len(keep) == len(words) {
		return s, true
	}
	if len(keep) == 0 {
		return s, false
	}
	kept := make([]transcriber.Word, len(keep))
	texts := make([]string, len(keep))
	for i, k := range keep {
		kept[i] = words[k]
		texts[i] = strings.TrimSpace(words[k].Text)
	}
	s.Text = strings.Join(texts, " ")
	if len(s.Words) > 0 {
		s.Words = kept
		s.Start = kept[0].Start
		s.End = kept[len(kept)-1].End
	}
	return s, true
}

// collapseRuns returns the indexes of words to keep after replacing each
// phrase repeated three or more times in a row by a single occurrence.
func collapseRuns(words []transcriber.Word) []int {
	keys := make([]string, len(words))
	for i, w := range words {
		keys[i] = normalize(w.Text)
	}
	same := func(a, b, n int) bool {
		for k := range n {
			if keys[a+k] != keys[b+k] {
				return false
			}
		}
		return true
	}
	var keep []int
	for i := 0; i < len(words); {
		skipped := false
		for n := min(collapseMaxGram, (len(words)-i)/3); n >= 1; n-- {
			reps := 1
			for i+(reps+1)*n <= len(words) && same(i, i+reps*n, n) {
				reps++
			}
			if reps >= 3 {
				for k := i; k < i+n; k++ {
					keep = append(keep, k)
				}
				i += reps * n
				skipped = true
				break
			}
		}
		if !skipped {
			keep = append(keep, i)
			i++
		}
	}
	return keep
}

// noContextArgs makes whisper-cli decode each window without the text before
// it. The prompt is kept: -mc caps prompt and rolling context together, so it
// is set to the prompt's size. That size is a rough token estimate; too high
// leaves a little rolling context, too low drops the start of the prompt.
func noContextArgs(prompt string) []string {
	if prompt == "" {
		return []string{"-mc", "0"}
	}
	budget := min(maxPromptTokens, utf8.RuneCountInString(prompt)/3+4)
	return []string{"--carry-initial-prompt", "-mc", strconv.Itoa(budget + 1)}
}

func renumber(t *transcriber.Transcription) {
	texts := make([]string, 0, len(t.Segments))
	for i := range t.Segments {
		t.Segments[i].ID = i
		if s := strings.TrimSpace(t.Segments[i].Text); s != "" {
			texts = append(texts, s)
		}
	}
	t.Text = strings.Join(texts, " ")
}
