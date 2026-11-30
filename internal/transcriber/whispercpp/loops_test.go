package whispercpp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"transcriber/internal/transcriber"
)

// seg builds a segment of evenly spread words starting at start.
func seg(start float64, text string) transcriber.Segment {
	fields := strings.Fields(text)
	s := transcriber.Segment{Text: text, Start: start}
	t := start
	for _, f := range fields {
		s.Words = append(s.Words, transcriber.Word{Text: f, Start: t, End: t + 0.3})
		t += 0.3
	}
	s.End = t
	return s
}

func texts(segs []transcriber.Segment) []string {
	out := make([]string, len(segs))
	for i, s := range segs {
		out[i] = s.Text
	}
	return out
}

func loopingSegments() []transcriber.Segment {
	segs := []transcriber.Segment{seg(0, "Velkommen til møtet i dag.")}
	for i := range 5 {
		segs = append(segs, seg(10+float64(i)*3, "Det er ikke noe vanskelig å oppgi noe av det."))
	}
	return append(segs, seg(40, "Så synger vi en sang."))
}

func TestDetectLoopsFindsRepeatedSentence(t *testing.T) {
	spans := detectLoops(loopingSegments())
	if len(spans) != 1 {
		t.Fatalf("spans = %v, want one", spans)
	}
	if spans[0].Start > 10 || spans[0].End < 22 || spans[0].End > 40 {
		t.Errorf("span %v should cover the repeats (10s–~25s) and nothing else", spans[0])
	}
}

func TestDetectLoopsIgnoresNaturalRepetition(t *testing.T) {
	cases := map[string][]transcriber.Segment{
		"three times": {
			seg(0, "Vi er dyrt kjøpt, sier han."),
			seg(5, "Vi er dyrt kjøpt. Det kostet."),
			seg(10, "Ja, vi er dyrt kjøpt."),
		},
		"spread over minutes": {
			seg(0, "jeg vil takke Gud for alt"),
			seg(70, "jeg vil takke Gud for møtet"),
			seg(140, "jeg vil takke Gud for vennene"),
			seg(210, "jeg vil takke Gud for livet"),
		},
	}
	for name, segs := range cases {
		if spans := detectLoops(segs); spans != nil {
			t.Errorf("%s: spans = %v, want none", name, spans)
		}
	}
}

func TestDetectLoopsWithoutWordTiming(t *testing.T) {
	segs := loopingSegments()
	for i := range segs {
		segs[i].Words = nil
	}
	if spans := detectLoops(segs); len(spans) != 1 {
		t.Fatalf("spans = %v, want one", spans)
	}
}

func TestSpliceTakesTheRunThatRepeatsLess(t *testing.T) {
	orig := loopingSegments()
	retry := []transcriber.Segment{
		seg(0, "Velkommen til møtet."),
		seg(11, "Det er ikke noe vanskelig å oppgi noe."),
		seg(16, "Vi tar vårt kors opp daglig."),
		seg(40, "Så synger vi."),
	}
	got := texts(splice(orig, retry, detectLoops(orig)))
	want := []string{
		"Velkommen til møtet i dag.",
		"Det er ikke noe vanskelig å oppgi noe.",
		"Vi tar vårt kors opp daglig.",
		"Så synger vi en sang.",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestSpliceKeepsOriginalWhenRetryIsNoBetter(t *testing.T) {
	orig := loopingSegments()
	got := splice(orig, orig, detectLoops(orig))
	if !slices.Equal(texts(got), texts(orig)) {
		t.Errorf("got %q, want the original", texts(got))
	}
}

func TestCollapseLoopsDropsRepeatedSegments(t *testing.T) {
	segs := loopingSegments()
	got := texts(collapseLoops(segs, detectLoops(segs)))
	want := []string{
		"Velkommen til møtet i dag.",
		"Det er ikke noe vanskelig å oppgi noe av det.",
		"Så synger vi en sang.",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestCollapseLoopsShortensRepeatsInsideASegment(t *testing.T) {
	segs := []transcriber.Segment{
		seg(0, "Og så Å åpner døren Å åpner døren Å åpner døren Å åpner døren Å åpner døren for ham."),
	}
	got := collapseLoops(segs, detectLoops(segs))
	if len(got) != 1 || got[0].Text != "Og så Å åpner døren for ham." {
		t.Fatalf("got %q", texts(got))
	}
	if len(got[0].Words) != 7 || got[0].End != got[0].Words[6].End {
		t.Errorf("words not trimmed with the text: %+v", got[0])
	}
}

func TestCollapseRunsKeepsPairs(t *testing.T) {
	words := seg(0, "nei nei det er det er sant").Words
	if got := collapseRuns(words); len(got) != len(words) {
		t.Errorf("kept %d of %d words; two repeats are not a run", len(got), len(words))
	}
}

func TestNoContextArgs(t *testing.T) {
	if got := noContextArgs(""); !slices.Equal(got, []string{"-mc", "0"}) {
		t.Errorf("no prompt: %q", got)
	}
	got := noContextArgs("Brødrestevnet på Brunstad.")
	if len(got) != 3 || got[0] != "--carry-initial-prompt" || got[1] != "-mc" || got[2] == "0" {
		t.Errorf("prompt: %q", got)
	}
	if got := noContextArgs(strings.Repeat("ord ", 1000)); got[2] != "225" {
		t.Errorf("long prompt budget = %s, want the 224-token cap + 1", got[2])
	}
}

// rawJSON renders segments in whisper-cli's --output-json-full shape.
func rawJSON(t *testing.T, segs []transcriber.Segment) []byte {
	t.Helper()
	type off struct {
		From int `json:"from"`
		To   int `json:"to"`
	}
	type tok struct {
		Text    string `json:"text"`
		Offsets off    `json:"offsets"`
		ID      int    `json:"id"`
	}
	type rs struct {
		Offsets off    `json:"offsets"`
		Text    string `json:"text"`
		Tokens  []tok  `json:"tokens"`
	}
	ms := func(s float64) int { return int(s*1000 + 0.5) }
	var out []rs
	for _, s := range segs {
		r := rs{Offsets: off{ms(s.Start), ms(s.End)}, Text: " " + s.Text}
		for _, w := range s.Words {
			r.Tokens = append(r.Tokens, tok{" " + w.Text, off{ms(w.Start), ms(w.End)}, 1000})
		}
		out = append(out, r)
	}
	data, err := json.Marshal(map[string]any{"result": map[string]string{"language": "no"}, "transcription": out})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// fakeLoopingWhisper loops on the first run and writes clean output when
// called with -mc, logging each call's arguments to calls.log.
func fakeLoopingWhisper(t *testing.T, dir string, retryOut []transcriber.Segment) string {
	t.Helper()
	first := filepath.Join(dir, "first.json")
	clean := filepath.Join(dir, "clean.json")
	if err := os.WriteFile(first, rawJSON(t, loopingSegments()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(clean, rawJSON(t, retryOut), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
echo "$@" >> "` + dir + `/calls.log"
out=""; src="` + first + `"
while [ $# -gt 0 ]; do
  case "$1" in
    -of) out="$2"; shift ;;
    -mc) src="` + clean + `" ;;
  esac
  shift
done
cp "$src" "$out.json"
`
	bin := filepath.Join(dir, "whisper-cli")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestTranscribeRetriesLoopWithoutContext(t *testing.T) {
	dir := t.TempDir()
	retryOut := []transcriber.Segment{
		seg(0, "Velkommen til møtet."),
		seg(11, "Vi tar vårt kors opp daglig."),
		seg(40, "Så synger vi."),
	}
	a := New(Config{Binary: fakeLoopingWhisper(t, dir, retryOut), ModelFile: "model.bin"})
	res, err := a.Transcribe(t.Context(), transcriber.Request{
		InputPath: "in.wav", Prompt: "Brødrestevnet på Brunstad.", WorkDir: filepath.Join(dir, "work"),
	}, func(float64) {})
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}

	got := texts(res.Transcription.Segments)
	want := []string{"Velkommen til møtet i dag.", "Vi tar vårt kors opp daglig.", "Så synger vi en sang."}
	if !slices.Equal(got, want) {
		t.Errorf("segments %q\nwant %q", got, want)
	}
	for i, s := range res.Transcription.Segments {
		if s.ID != i {
			t.Errorf("segment %d has ID %d", i, s.ID)
		}
	}
	if res.Transcription.Text != strings.Join(want, " ") {
		t.Errorf("text = %q", res.Transcription.Text)
	}

	log, _ := os.ReadFile(filepath.Join(dir, "calls.log"))
	calls := strings.Split(strings.TrimSpace(string(log)), "\n")
	if len(calls) != 2 {
		t.Fatalf("whisper-cli ran %d times, want 2", len(calls))
	}
	if strings.Contains(calls[0], "-mc") {
		t.Errorf("first run already limited context: %s", calls[0])
	}
	if !strings.Contains(calls[1], "--carry-initial-prompt") || !strings.Contains(calls[1], "--prompt") {
		t.Errorf("retry dropped the prompt: %s", calls[1])
	}
}

func TestTranscribeCollapsesLoopTheRetryKeeps(t *testing.T) {
	dir := t.TempDir()
	a := New(Config{Binary: fakeLoopingWhisper(t, dir, loopingSegments()), ModelFile: "model.bin"})
	res, err := a.Transcribe(t.Context(), transcriber.Request{InputPath: "in.wav", WorkDir: filepath.Join(dir, "work")}, nil)
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if n := strings.Count(res.Transcription.Text, "vanskelig"); n != 1 {
		t.Errorf("repeat kept %d times: %q", n, res.Transcription.Text)
	}
}

func TestTranscribeSkipsRetryWithoutLoop(t *testing.T) {
	dir := t.TempDir()
	a := New(Config{Binary: fakeWhisper(t, dir), ModelFile: "model.bin"})
	if _, err := a.Transcribe(t.Context(), transcriber.Request{InputPath: "in.wav", WorkDir: filepath.Join(dir, "work")}, nil); err != nil {
		t.Fatal(err)
	}
	log, _ := os.ReadFile(filepath.Join(dir, "calls.log"))
	if n := strings.Count(strings.TrimSpace(string(log)), "\n") + 1; n != 1 {
		t.Errorf("whisper-cli ran %d times, want 1", n)
	}
}
