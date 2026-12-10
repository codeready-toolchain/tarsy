package config

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// FieldSetNone is the reserved selector that turns field extraction off for a
// chain when defaults.field_set is set. The catalog may not define it.
const FieldSetNone = "none"

const (
	// DefaultFieldMaxValues applies when a field omits max_values.
	DefaultFieldMaxValues = 10
	// MaxFieldMaxValues is the largest accepted max_values.
	MaxFieldMaxValues = 100
	// MaxFieldValueLength is the longest accepted value, in characters.
	MaxFieldValueLength = 256
)

var fieldNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

var fieldSetAllowedKeys = map[string]bool{
	"instructions": true,
	"fields":       true,
}

var fieldSpecAllowedKeys = map[string]bool{
	"name":            true,
	"description":     true,
	"pattern":         true,
	"max_values":      true,
	"required_labels": true,
}

var fieldSpecKeyHints = map[string]string{
	"label":     "name",
	"max_items": "max_values",
	"labels":    "required_labels",
}

// FieldSet is one named entry in the field_sets catalog. Fields is a sequence
// so prompt order follows YAML order.
type FieldSet struct {
	Instructions string      `yaml:"instructions,omitempty"`
	Fields       []FieldSpec `yaml:"fields"`
}

// FieldSpec is one named field: a list of short strings the extractor copies
// from the final analysis.
type FieldSpec struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	// Pattern is an optional RE2 expression every value must fully match.
	// Anchored at both ends whether or not the author writes ^…$.
	Pattern string `yaml:"pattern,omitempty"`
	// MaxValues caps the number of distinct values. Nil → DefaultFieldMaxValues.
	MaxValues *int `yaml:"max_values,omitempty"`
	// RequiredLabels limits the field to sessions that have at least one of
	// these labels. Empty → the field always applies.
	RequiredLabels []string `yaml:"required_labels,omitempty"`
}

// UnmarshalYAML rejects unknown keys and trims instructions.
func (s *FieldSet) UnmarshalYAML(value *yaml.Node) error {
	type raw FieldSet
	if err := decodeMapping(value, fieldSetAllowedKeys, nil, (*raw)(s)); err != nil {
		return err
	}
	s.Instructions = strings.TrimSpace(s.Instructions)
	return nil
}

// UnmarshalYAML rejects unknown keys and trims string values.
func (f *FieldSpec) UnmarshalYAML(value *yaml.Node) error {
	type raw FieldSpec
	if err := decodeMapping(value, fieldSpecAllowedKeys, fieldSpecKeyHints, (*raw)(f)); err != nil {
		return err
	}
	f.Name = strings.TrimSpace(f.Name)
	f.Description = strings.TrimSpace(f.Description)
	f.Pattern = strings.TrimSpace(f.Pattern)
	for i, l := range f.RequiredLabels {
		f.RequiredLabels[i] = strings.TrimSpace(l)
	}
	return nil
}

// ValidFieldName reports whether s is a valid field name: a lowercase letter,
// then up to 62 lowercase letters, digits, or underscores.
func ValidFieldName(s string) bool {
	return fieldNameRe.MatchString(s)
}

// EffectiveMaxValues returns max_values, or DefaultFieldMaxValues when unset.
func (f FieldSpec) EffectiveMaxValues() int {
	if f.MaxValues == nil {
		return DefaultFieldMaxValues
	}
	return *f.MaxValues
}

// CompilePattern returns the anchored pattern, or nil when no pattern is set.
func (f FieldSpec) CompilePattern() (*regexp.Regexp, error) {
	if f.Pattern == "" {
		return nil, nil
	}
	if _, err := regexp.Compile(f.Pattern); err != nil {
		return nil, err
	}
	return regexp.Compile(`^(?:` + f.Pattern + `)$`)
}

// AppliesTo reports whether the field applies to a session with these labels.
// A field without required_labels always applies. Labels compare
// case-insensitively; nil and empty labels match no required label.
func (f FieldSpec) AppliesTo(labels []string) bool {
	if len(f.RequiredLabels) == 0 {
		return true
	}
	for _, want := range f.RequiredLabels {
		for _, have := range labels {
			if strings.EqualFold(want, have) {
				return true
			}
		}
	}
	return false
}

// ApplicableFields returns the fields that apply to a session with these
// labels, in config order.
func (s FieldSet) ApplicableFields(labels []string) []FieldSpec {
	var out []FieldSpec
	for _, f := range s.Fields {
		if f.AppliesTo(labels) {
			out = append(out, f)
		}
	}
	return out
}

// ResolveFieldSet returns the catalog entry for the last non-empty selector.
// Returns nil when every layer is empty or the winning selector is none.
func ResolveFieldSet(catalog map[string]FieldSet, layers ...string) (*FieldSet, error) {
	name := ""
	for _, layer := range layers {
		if layer != "" {
			name = layer
		}
	}
	if name == "" || name == FieldSetNone {
		return nil, nil
	}
	s, ok := catalog[name]
	if !ok {
		return nil, fmt.Errorf("unknown field set %q", name)
	}
	s.Fields = slices.Clone(s.Fields)
	return &s, nil
}
