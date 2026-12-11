package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/codeready-toolchain/tarsy/pkg/config"
)

// fencedBlockRe matches a response wrapped in one Markdown code fence, with or
// without a language tag.
var fencedBlockRe = regexp.MustCompile("(?s)^```[A-Za-z0-9_-]*[ \t]*\n(.*?)\n?```$")

// ParseFields parses and validates a field-extraction response against the
// applicable fields. The result is never partially accepted: one invalid value
// fails the whole response. On success the map is non-nil (possibly empty),
// keyed by canonical field name, with no empty fields.
func ParseFields(text string, fields []config.FieldSpec) (map[string][]string, error) {
	body := strings.TrimSpace(text)
	if body == "" {
		return nil, errors.New("the response was empty")
	}
	if m := fencedBlockRe.FindStringSubmatch(body); m != nil && !strings.Contains(m[1], "```") {
		body = strings.TrimSpace(m[1])
	}

	byLower := make(map[string]config.FieldSpec, len(fields))
	names := make([]string, len(fields))
	for i, f := range fields {
		byLower[strings.ToLower(f.Name)] = f
		names[i] = f.Name
	}
	allowed := strings.Join(names, ", ")

	dec := json.NewDecoder(strings.NewReader(body))
	tok, err := dec.Token()
	if err != nil {
		return nil, errors.New("the response is not a JSON object")
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("the response is not a JSON object")
	}

	result := make(map[string][]string)
	seen := make(map[string]string, len(fields))
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("the response is not valid JSON: %v", err)
		}
		key, _ := keyTok.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, fmt.Errorf("the response is not valid JSON: %v", err)
		}

		spec, ok := byLower[strings.ToLower(strings.TrimSpace(key))]
		if !ok {
			return nil, fmt.Errorf("unknown field %q; allowed: %s", key, allowed)
		}
		if prev, dup := seen[spec.Name]; dup {
			return nil, fmt.Errorf("field %q appears more than once (%q and %q)", spec.Name, prev, key)
		}
		seen[spec.Name] = key

		values, err := parseFieldValues(spec, raw)
		if err != nil {
			return nil, err
		}
		if len(values) > 0 {
			result[spec.Name] = values
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("the response is not valid JSON: %v", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("the response has text after the JSON object; answer with one JSON object and nothing else")
	}
	return result, nil
}

// parseFieldValues decodes one field's value (array of strings, a bare string,
// or null), trims, drops empties, validates each value and dedupes in
// first-seen order.
func parseFieldValues(spec config.FieldSpec, raw json.RawMessage) ([]string, error) {
	raw = bytes.TrimSpace(raw)
	var items []string
	switch {
	case bytes.Equal(raw, []byte("null")):
		return nil, nil
	case len(raw) > 0 && raw[0] == '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("field %q: invalid string: %v", spec.Name, err)
		}
		items = []string{s}
	case len(raw) > 0 && raw[0] == '[':
		var elems []json.RawMessage
		if err := json.Unmarshal(raw, &elems); err != nil {
			return nil, fmt.Errorf("field %q: invalid array: %v", spec.Name, err)
		}
		for i, e := range elems {
			e = bytes.TrimSpace(e)
			if len(e) == 0 || e[0] != '"' {
				return nil, fmt.Errorf("field %q: value %d is %s, expected a string", spec.Name, i+1, jsonKind(e))
			}
			var s string
			if err := json.Unmarshal(e, &s); err != nil {
				return nil, fmt.Errorf("field %q: value %d: invalid string: %v", spec.Name, i+1, err)
			}
			items = append(items, s)
		}
	default:
		return nil, fmt.Errorf("field %q is %s, expected an array of strings", spec.Name, jsonKind(raw))
	}

	pattern, err := spec.CompilePattern()
	if err != nil {
		// Validated at config load; reaching this is a programming error.
		return nil, fmt.Errorf("field %q: invalid pattern: %v", spec.Name, err)
	}

	var values []string
	for _, item := range items {
		v := strings.TrimSpace(item)
		if v == "" {
			continue
		}
		// PostgreSQL jsonb rejects \u0000; letting it through would fail the
		// terminal session write.
		if strings.ContainsRune(v, 0) {
			return nil, fmt.Errorf("field %q: value %q contains a NUL character", spec.Name, truncateForError(v))
		}
		if n := utf8.RuneCountInString(v); n > config.MaxFieldValueLength {
			return nil, fmt.Errorf("field %q: value %q is %d characters, the limit is %d",
				spec.Name, truncateForError(v), n, config.MaxFieldValueLength)
		}
		if pattern != nil && !pattern.MatchString(v) {
			return nil, fmt.Errorf("field %q: value %q does not match the pattern %s", spec.Name, truncateForError(v), spec.Pattern)
		}
		if !slices.Contains(values, v) {
			values = append(values, v)
		}
	}
	if limit := spec.EffectiveMaxValues(); len(values) > limit {
		return nil, fmt.Errorf("field %q has %d values, the limit is %d", spec.Name, len(values), limit)
	}
	return values, nil
}

func jsonKind(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "empty"
	}
	switch raw[0] {
	case '{':
		return "an object"
	case '[':
		return "an array"
	case 't', 'f':
		return "a boolean"
	case 'n':
		return "null"
	case '"':
		return "a string"
	default:
		return "a number"
	}
}

// truncateForError keeps reminder text short when a value is long.
func truncateForError(s string) string {
	const limit = 80
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit]) + "…"
}
