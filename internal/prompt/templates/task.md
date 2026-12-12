{{template "rules.md" .}}
# Your task{{if .Task}}: {{.Task}}{{end}}
{{- if .Target}}

The task's check reported: `{{.Target}}`
{{- end}}

{{.TaskPrompt}}
