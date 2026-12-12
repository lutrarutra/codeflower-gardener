package marker

import (
	"strings"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	m := Marker{Kind: "task", Task: "deps", Agent: "claude", Target: "1.2.3 -- with } and -->"}
	text := "A summary.\n\n" + Encode(m)
	if strings.Count(text, "-->") != 1 {
		t.Fatalf("the target must not end the comment early: %s", text)
	}
	got, ok := Find(text)
	if !ok || got != m {
		t.Fatalf("Find = %+v %v, want %+v", got, ok, m)
	}
	if Strip(text) != "A summary." {
		t.Fatalf("Strip = %q", Strip(text))
	}
}

func TestFindTakesTheLast(t *testing.T) {
	text := Encode(Marker{Kind: "ack", Run: "a"}) + "\n" + Encode(Marker{Kind: "ack", Run: "b"})
	if got, _ := Find(text); got.Run != "b" {
		t.Fatalf("got %+v", got)
	}
	if _, ok := Find("no marker <!-- other -->"); ok {
		t.Fatal("found a marker in plain text")
	}
}
