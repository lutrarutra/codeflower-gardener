package cli

import (
	"bufio"
	"bytes"
	"errors"
	"strings"
	"testing"
)

var agents = []option{{Key: "claude", Label: "claude"}, {Key: "codex", Label: "codex"}, {Key: "dsh", Label: "dsh"}}

func lines(input string) (*prompter, *bytes.Buffer) {
	var out bytes.Buffer
	return newPrompter(strings.NewReader(input), &out), &out
}

func TestChooseByLine(t *testing.T) {
	for input, want := range map[string]int{
		"\n":                  1, // the fallback
		"3\n":                 2,
		"Codex\n":             1,
		"nope\n9\ndsh\n":      2, // asks again until an answer fits
		"":                    1, // no input: the fallback
		"  claude  \nextra\n": 0,
	} {
		p, out := lines(input)
		got, err := p.choose("Which agent?", agents, 1)
		if err != nil || got != want {
			t.Errorf("%q: %d, %v; want %d\n%s", input, got, err, want, out)
		}
	}
	p, out := lines("x\n2\n")
	p.choose("Which agent?", agents, 0)
	if !strings.Contains(out.String(), "  2. codex") || !strings.Contains(out.String(), `"x" is not one of them`) {
		t.Errorf("output:\n%s", out)
	}
}

// TestMenu drives the arrow-key menu with the bytes a terminal in raw mode
// sends.
func TestMenu(t *testing.T) {
	for input, want := range map[string]int{
		"\r":             0,
		"\x1b[B\r":       1, // down
		"\x1b[A\r":       2, // up wraps to the last
		"\x1bOB\x1bOB\r": 2, // application-mode arrows
		"jjj\r":          0, // wraps
		"jk\r":           0,
		"3\r":            2,
		"9x\r":           0, // ignored keys
	} {
		var out bytes.Buffer
		p := &prompter{in: bufio.NewReader(strings.NewReader(input)), out: &out, fd: -1}
		got, err := p.menu("Which agent?", agents, 0)
		if err != nil || got != want {
			t.Errorf("%q: %d, %v; want %d", input, got, err, want)
		}
		if !strings.Contains(out.String(), "Which agent? \x1b[36m"+agents[want].Label) {
			t.Errorf("%q: the menu does not end with the answer:\n%q", input, out.String())
		}
	}
	for _, input := range []string{"\x03", "q", "\x1b", ""} {
		p := &prompter{in: bufio.NewReader(strings.NewReader(input)), out: &bytes.Buffer{}, fd: -1}
		if _, err := p.menu("Which agent?", agents, 0); err == nil || (input != "" && !errors.Is(err, errStopped)) {
			t.Errorf("%q: %v", input, err)
		}
	}
}

func TestFit(t *testing.T) {
	if got := fit("abcdef", 4); got != "abc…" {
		t.Errorf("%q", got)
	}
	if got := fit("äbc", 3); got != "äbc" {
		t.Errorf("%q", got)
	}
}
