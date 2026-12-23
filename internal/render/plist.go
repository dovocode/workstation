package render

import (
	"slices"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
)

// LaunchAgent serializes a LaunchAgent declaration as an Apple XML property list.
func LaunchAgent(res ir.Resource) string {
	lines := []string{
		`<?xml version="1.0" encoding="UTF-8"?>`,
		`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">`,
		`<plist version="1.0">`,
		`<dict>`,
		`  <key>Label</key>`,
		`  <string>` + escapeXML(res.Label) + `</string>`,
		`  <key>ProgramArguments</key>`,
		`  <array>`,
		`    <string>` + escapeXML(res.Program) + `</string>`,
	}
	for _, arg := range res.Args {
		lines = append(lines, `    <string>`+escapeXML(arg)+`</string>`)
	}
	lines = append(lines, `  </array>`)

	runAtLoad := true
	if res.RunAtLoad != nil {
		runAtLoad = *res.RunAtLoad
	}
	if runAtLoad {
		lines = append(lines, `  <key>RunAtLoad</key>`, `  <true/>`)
	}
	if res.KeepAlive != nil && *res.KeepAlive {
		lines = append(lines, `  <key>KeepAlive</key>`, `  <true/>`)
	}
	if len(res.Environment) > 0 {
		keys := make([]string, 0, len(res.Environment))
		for k := range res.Environment {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		lines = append(lines, `  <key>EnvironmentVariables</key>`, `  <dict>`)
		for _, k := range keys {
			lines = append(lines,
				`    <key>`+escapeXML(k)+`</key>`,
				`    <string>`+escapeXML(res.Environment[k])+`</string>`,
			)
		}
		lines = append(lines, `  </dict>`)
	}
	if res.StdoutPath != "" {
		lines = append(lines, `  <key>StandardOutPath</key>`, `  <string>`+escapeXML(res.StdoutPath)+`</string>`)
	}
	if res.StderrPath != "" {
		lines = append(lines, `  <key>StandardErrorPath</key>`, `  <string>`+escapeXML(res.StderrPath)+`</string>`)
	}
	lines = append(lines, `</dict>`, `</plist>`, ``)
	return strings.Join(lines, "\n")
}

func escapeXML(value string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&apos;",
	)
	return r.Replace(value)
}
