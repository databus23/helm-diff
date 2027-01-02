{{- range . -}}
{{ .Name }} {{ .Change }}{{ range .ChangePaths }} {{ . }}{{ end }}
{{- end -}}
