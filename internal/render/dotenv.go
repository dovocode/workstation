package render

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var (
	dotenvKeyRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	dotenvBlankRe  = regexp.MustCompile(`^\s*(?:#.*)?$`)
	dotenvAssignRe = regexp.MustCompile(`^(\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*)(.*)$`)
	dotenvRHSRe    = regexp.MustCompile(`^(?:'(?:[^']*)'|"(?:[^"\\]|\\.)*"|[^'"#]*?)(\s*(?:#.*)?)$`)
)

type dotenvEntry struct {
	index  int
	prefix string
	suffix string
}

type parsedDotenv struct {
	lines   []string
	entries map[string]dotenvEntry
}

// dotenvValues validates literal dotenv strings without shell expansion.
func dotenvValues(value any) (map[string]string, []string, error) {
	result := map[string]string{}
	switch typed := value.(type) {
	case map[string]string:
		for k, v := range typed {
			if err := validateDotenvPair(k, v); err != nil {
				return nil, nil, err
			}
			result[k] = v
		}
	case map[string]any:
		for k, raw := range typed {
			v, ok := raw.(string)
			if !ok {
				return nil, nil, fmt.Errorf("invalid dotenv key or value for %s: use single-line strings without single quotes or NUL", k)
			}
			if err := validateDotenvPair(k, v); err != nil {
				return nil, nil, err
			}
			result[k] = v
		}
	default:
		return nil, nil, fmt.Errorf("dotenv values must be an object of strings")
	}
	keys := make([]string, 0, len(result))
	for k := range result {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return result, keys, nil
}

func validateDotenvPair(key, val string) error {
	if !dotenvKeyRe.MatchString(key) || strings.ContainsAny(val, "\r\n\x00'") {
		return fmt.Errorf("invalid dotenv key or value for %s: use single-line strings without single quotes or NUL", key)
	}
	return nil
}

func splitPreservingNewlines(text string) []string {
	if text == "" {
		return nil
	}
	var lines []string
	start := 0
	for i := 0; i < len(text); i++ {
		if text[i] == '\n' {
			lines = append(lines, text[start:i+1])
			start = i + 1
		}
	}
	if start < len(text) {
		lines = append(lines, text[start:])
	}
	return lines
}

func parseDotenv(text string) (*parsedDotenv, error) {
	lines := splitPreservingNewlines(text)
	entries := make(map[string]dotenvEntry)
	for i, line := range lines {
		eol := ""
		body := line
		if strings.HasSuffix(body, "\r\n") {
			eol = "\r\n"
			body = body[:len(body)-2]
		} else if strings.HasSuffix(body, "\n") {
			eol = "\n"
			body = body[:len(body)-1]
		}
		if dotenvBlankRe.MatchString(body) {
			continue
		}
		m := dotenvAssignRe.FindStringSubmatch(body)
		if m == nil {
			return nil, fmt.Errorf("unsupported dotenv syntax at line %d", i+1)
		}
		key := m[2]
		if _, exists := entries[key]; exists {
			return nil, fmt.Errorf("duplicate dotenv key: %s", key)
		}
		rhs := m[3]
		valMatch := dotenvRHSRe.FindStringSubmatch(rhs)
		if valMatch == nil {
			return nil, fmt.Errorf("unsupported dotenv quoting at line %d", i+1)
		}
		entries[key] = dotenvEntry{
			index:  i,
			prefix: m[1],
			suffix: valMatch[1] + eol,
		}
	}
	return &parsedDotenv{lines: lines, entries: entries}, nil
}

// MergeDotenv merges declared keys into existing dotenv text, preserving unrelated lines and comments.
func MergeDotenv(text string, values any) (string, error) {
	data, keys, err := dotenvValues(values)
	if err != nil {
		return "", err
	}
	parsed, err := parseDotenv(text)
	if err != nil {
		return "", err
	}
	newline := "\n"
	if strings.Contains(text, "\r\n") {
		newline = "\r\n"
	}
	for _, key := range keys {
		val := data[key]
		if entry, ok := parsed.entries[key]; ok {
			parsed.lines[entry.index] = fmt.Sprintf("%s'%s'%s", entry.prefix, val, entry.suffix)
		} else {
			if len(parsed.lines) > 0 && !strings.HasSuffix(parsed.lines[len(parsed.lines)-1], "\n") {
				parsed.lines = append(parsed.lines, newline)
			}
			parsed.lines = append(parsed.lines, fmt.Sprintf("%s='%s'%s", key, val, newline))
		}
	}
	return strings.Join(parsed.lines, ""), nil
}

// RestoreDotenv restores only declared keys from their original lines, retaining unowned lines.
func RestoreDotenv(text, original string, values any) (string, error) {
	_, keys, err := dotenvValues(values)
	if err != nil {
		return "", err
	}
	current, err := parseDotenv(text)
	if err != nil {
		return "", err
	}
	prior, err := parseDotenv(original)
	if err != nil {
		return "", err
	}
	for _, key := range keys {
		if entry, ok := current.entries[key]; ok {
			if old, hadOld := prior.entries[key]; hadOld {
				current.lines[entry.index] = prior.lines[old.index]
			} else {
				current.lines[entry.index] = ""
			}
		}
	}
	return strings.Join(current.lines, ""), nil
}
