package diag

import (
	"fmt"
	"strings"
)

// Span locates a region in a source file (1-indexed lines and columns).
type Span struct {
	File    string
	Line    int
	Col     int
	EndLine int
	EndCol  int
}

// Diagnostic is a single structured compiler error or warning.
type Diagnostic struct {
	Span    Span
	Code    string
	Message string
	Hint    string
}

// Error implements error for single-diagnostic formatting.
func (d Diagnostic) Error() string {
	if d.Span.File == "" {
		return d.Message
	}
	return fmt.Sprintf("%s:%d:%d: %s", d.Span.File, d.Span.Line, d.Span.Col, d.Message)
}

// FormatPretty renders a diagnostic with source context and caret underline.
func (d Diagnostic) FormatPretty(sources map[string]string) string {
	var buf strings.Builder
	prefix := "error"
	if d.Code != "" {
		prefix = fmt.Sprintf("error[%s]", d.Code)
	}
	fmt.Fprintf(&buf, "%s: %s\n", prefix, d.Message)
	if d.Span.File != "" && d.Span.Line > 0 {
		fmt.Fprintf(&buf, "  --> %s:%d:%d\n", d.Span.File, d.Span.Line, d.Span.Col)
		if src, ok := sources[d.Span.File]; ok {
			lines := strings.Split(src, "\n")
			if d.Span.Line <= len(lines) {
				lineText := strings.TrimRight(lines[d.Span.Line-1], "\r")
				lineNum := fmt.Sprintf("%d", d.Span.Line)
				pad := strings.Repeat(" ", len(lineNum))
				fmt.Fprintf(&buf, "%s |\n", pad)
				fmt.Fprintf(&buf, "%s | %s\n", lineNum, lineText)
				col := d.Span.Col
				if col < 1 {
					col = 1
				}
				width := 1
				if d.Span.EndLine == d.Span.Line && d.Span.EndCol > col {
					width = d.Span.EndCol - col
				}
				fmt.Fprintf(&buf, "%s | %s%s\n", pad, strings.Repeat(" ", col-1), strings.Repeat("^", width))
			}
		}
	}
	if d.Hint != "" {
		fmt.Fprintf(&buf, "  hint: %s\n", d.Hint)
	}
	return buf.String()
}

// Bag collects multiple diagnostics across lexing, parsing, and type-checking.
type Bag struct {
	Items []Diagnostic
}

// Add appends a diagnostic to the bag.
func (b *Bag) Add(span Span, code, message, hint string) {
	b.Items = append(b.Items, Diagnostic{
		Span:    span,
		Code:    code,
		Message: message,
		Hint:    hint,
	})
}

// HasErrors reports whether any diagnostic was recorded.
func (b *Bag) HasErrors() bool {
	return len(b.Items) > 0
}

// FormatPretty formats all collected diagnostics.
func (b *Bag) FormatPretty(sources map[string]string) string {
	var buf strings.Builder
	for i, d := range b.Items {
		if i > 0 {
			buf.WriteByte('\n')
		}
		buf.WriteString(d.FormatPretty(sources))
	}
	return buf.String()
}
