package event

import "testing"

func TestParse(t *testing.T) {
	cases := []struct {
		name, payload string
		want          Event
	}{
		{"schedule", `{"schedule":"23 * * * *"}`, Event{Kind: Schedule}},
		{"issues", `{"action":"labeled","label":{"name":"gardener"},"issue":{"number":4},"sender":{"login":"a","type":"User"}}`,
			Event{Kind: IssueLabeled, Number: 4, Label: "gardener"}},
		{"issues", `{"action":"opened","issue":{"number":4}}`, Event{Kind: Unsupported}},
		{"issue_comment", `{"action":"created","issue":{"number":5},"comment":{"id":9,"body":"hi"}}`,
			Event{Kind: IssueComment, Number: 5, CommentID: 9, CommentKind: "issue", Body: "hi"}},
		{"issue_comment", `{"action":"created","issue":{"number":6,"pull_request":{"url":"x"}},"comment":{"id":9,"body":"hi"}}`,
			Event{Kind: PRComment, Number: 6, CommentID: 9, CommentKind: "issue", Body: "hi"}},
		{"issue_comment", `{"action":"edited","issue":{"number":6},"comment":{"id":9,"body":"hi"}}`, Event{Kind: Unsupported}},
		{"pull_request_review", `{"action":"submitted","pull_request":{"number":7},"review":{"id":3,"body":"b","state":"CHANGES_REQUESTED"}}`,
			Event{Kind: PRReview, Number: 7, CommentID: 3, CommentKind: "review", Body: "b", ReviewState: "changes_requested"}},
		{"push", `{}`, Event{Kind: Unsupported}},
	}
	for _, c := range cases {
		got, err := Parse(c.name, []byte(c.payload), "")
		if err != nil {
			t.Fatal(err)
		}
		got.Sender = c.want.Sender
		if got != c.want {
			t.Errorf("%s %s: %+v, want %+v", c.name, c.payload, got, c.want)
		}
	}
	dispatch, _ := Parse("workflow_dispatch", []byte(`{}`), " deps ")
	if dispatch.Kind != Dispatch || dispatch.Task != "deps" {
		t.Fatalf("dispatch %+v", dispatch)
	}
}

func TestMentions(t *testing.T) {
	trigger := "@codeflower-gardener"
	for text, want := range map[string]bool{
		"@codeflower-gardener please fix":         true,
		"thanks, @CodeFlower-Gardener!":           true,
		"(@codeflower-gardener)":                  true,
		"@codeflower-gardener-x do it":            false,
		"email@codeflower-gardener.com":           false,
		"> @codeflower-gardener quoted\nthanks":   false,
		"> quoted\n\n@codeflower-gardener also x": true,
		"nothing here":                            false,
	} {
		if got := Mentions(text, trigger); got != want {
			t.Errorf("Mentions(%q) = %v, want %v", text, got, want)
		}
	}
	if !Mentions("/gardener go", "/gardener") {
		t.Fatal("slash trigger")
	}
}
