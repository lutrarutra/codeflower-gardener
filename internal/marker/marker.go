// Package marker reads and writes the hidden note the gardener leaves in the
// pull requests, issues and comments it writes, so later runs know what they
// came from: the chat a pull request belongs to, and the runs counted
// towards the limits.
package marker

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Marker is what the gardener records about a run.
type Marker struct {
	// Kind is task, issue or reply for pull requests and issues; ack for the
	// comment that answers a request.
	Kind   string `json:"kind"`
	Task   string `json:"task,omitempty"`
	Issue  int    `json:"issue,omitempty"`
	Agent  string `json:"agent,omitempty"`
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
	// Target is the task's check output when the run was made.
	Target string `json:"target,omitempty"`
	// Run is the run's id (on ack comments).
	Run string `json:"run,omitempty"`
	// Chat is the chat that made a pull request, which follow-ups on it
	// continue.
	Chat string `json:"chat,omitempty"`
}

const prefix = "<!-- codeflower-gardener "

var pattern = regexp.MustCompile(`<!-- codeflower-gardener (\{.*?\}) -->`)

// Encode is the marker as an HTML comment, invisible on GitHub.
func Encode(m Marker) string {
	data, _ := json.Marshal(m)
	// "--" would end the comment early.
	return prefix + strings.ReplaceAll(string(data), "--", `--`) + " -->"
}

// Find returns the last marker in a text.
func Find(text string) (Marker, bool) {
	matches := pattern.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return Marker{}, false
	}
	var m Marker
	if err := json.Unmarshal([]byte(matches[len(matches)-1][1]), &m); err != nil {
		return Marker{}, false
	}
	return m, true
}

// Strip removes markers from a text.
func Strip(text string) string {
	return strings.TrimSpace(pattern.ReplaceAllString(text, ""))
}
