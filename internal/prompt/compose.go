package prompt

import (
	"bytes"
	"embed"
	"strings"
	"text/template"
)

//go:embed templates/*.md
var files embed.FS

var templates = template.Must(template.New("").ParseFS(files, "templates/*.md"))

// Where things are inside the sandbox.
const (
	// OutputFolder is the --output folder's name, mounted at /data/output/<name>.
	OutputFolder = "gardener"
	// ContextFolder is the --input folder's name, mounted at /data/input/<name>.
	ContextFolder = "context"
)

// Data fills a prompt template.
type Data struct {
	// Repo, Output and Context are paths inside the sandbox.
	Repo, Output, Context string
	// Checkout is the branch checked out; Base the default branch.
	Checkout, Base string
	Setup          string

	// Task runs.
	Task, TaskPrompt, Target string

	// Issue runs.
	Issue      int
	IssueTitle string
	Extra      string

	// Reply runs.
	PR                int
	Sender, Request   string
	HasTask, HasIssue bool

	// Follow-ups: what was said since the chat's last run (Entries, or the
	// file EntriesFile in the context folder when it is long), and the
	// commits people pushed meanwhile (Moved).
	Entries, EntriesFile string
	Moved                string
}

// maxInlineRequest is the longest request quoted in the prompt; longer ones
// are only named (request.md).
const maxInlineRequest = 3000

// MaxInline is the longest discussion quoted in a prompt; longer ones are
// written to a file the prompt names.
const MaxInline = maxInlineRequest

// Compose renders the prompt for a kind of run: task, issue, reply or
// followup.
func Compose(kind string, data Data) (string, error) {
	data.TaskPrompt = strings.ReplaceAll(strings.TrimSpace(data.TaskPrompt), "{{target}}", data.Target)
	data.Extra = strings.TrimSpace(data.Extra)
	if len(data.Request) > maxInlineRequest {
		data.Request = ""
	} else {
		data.Request = Quote(data.Request)
	}
	var out bytes.Buffer
	if err := templates.ExecuteTemplate(&out, kind+".md", data); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()) + "\n", nil
}

// Quote turns text into a Markdown block quote.
func Quote(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	for index, line := range lines {
		lines[index] = strings.TrimRight("> "+line, " ")
	}
	return strings.Join(lines, "\n")
}
