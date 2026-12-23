package resources

import (
	"fmt"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
)

type injectionSpec struct {
	start   string
	end     string
	content string
}

func parseInjectionData(res ir.Resource) (injectionSpec, error) {
	m, ok := res.Value.(map[string]any)
	if !ok {
		return injectionSpec{}, fmt.Errorf("invalid injection markers or content: %s", res.Target)
	}
	start, okS := m["start"].(string)
	end, okE := m["end"].(string)
	content, okC := m["content"].(string)
	if !okS || !okE || !okC || start == "" || end == "" || start == end ||
		strings.Contains(content, start) || strings.Contains(content, end) {
		return injectionSpec{}, fmt.Errorf("invalid injection markers or content: %s", res.Target)
	}
	return injectionSpec{start: start, end: end, content: content}, nil
}

// InjectionRange locates one unique ordered pair of markers in text.
func InjectionRange(text string, res ir.Resource) (int, int, error) {
	spec, err := parseInjectionData(res)
	if err != nil {
		return 0, 0, err
	}
	left := strings.Index(text, spec.start)
	right := strings.Index(text, spec.end)
	if left < 0 || right < left+len(spec.start) ||
		strings.Contains(text[left+1:], spec.start) ||
		strings.Contains(text[right+1:], spec.end) {
		return 0, 0, fmt.Errorf("expected one ordered pair of injection markers in %s", res.Target)
	}
	return left + len(spec.start), right, nil
}

// InjectContent replaces only bytes between the declared markers.
func InjectContent(text string, res ir.Resource, replacement *string) (string, error) {
	start, end, err := InjectionRange(text, res)
	if err != nil {
		return "", err
	}
	body := ""
	if replacement != nil {
		body = *replacement
	} else {
		spec, err := parseInjectionData(res)
		if err != nil {
			return "", err
		}
		body = spec.content
	}
	return text[:start] + body + text[end:], nil
}
