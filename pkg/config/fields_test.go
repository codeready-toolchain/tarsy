package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestFieldSetYAML(t *testing.T) {
	t.Parallel()

	t.Run("decodes and trims all keys", func(t *testing.T) {
		t.Parallel()
		var s FieldSet
		err := yaml.Unmarshal([]byte(`
instructions: |
  Values must come from tool output.
fields:
  - name: " hosts "
    description: " Affected hosts. "
    pattern: ' ^[a-z0-9.-]+$ '
    max_values: 5
  - name: services
    description: Causing services.
    required_labels: [" action ", page]
`), &s)
		require.NoError(t, err)
		assert.Equal(t, "Values must come from tool output.", s.Instructions)
		require.Len(t, s.Fields, 2)
		assert.Equal(t, "hosts", s.Fields[0].Name)
		assert.Equal(t, "Affected hosts.", s.Fields[0].Description)
		assert.Equal(t, "^[a-z0-9.-]+$", s.Fields[0].Pattern)
		require.NotNil(t, s.Fields[0].MaxValues)
		assert.Equal(t, 5, *s.Fields[0].MaxValues)
		assert.Nil(t, s.Fields[0].RequiredLabels)
		assert.Nil(t, s.Fields[1].MaxValues)
		assert.Equal(t, []string{"action", "page"}, s.Fields[1].RequiredLabels)
	})

	t.Run("rejects unknown set key", func(t *testing.T) {
		t.Parallel()
		var s FieldSet
		err := yaml.Unmarshal([]byte(`
multi: true
fields:
  - name: hosts
    description: Hosts.
`), &s)
		require.Error(t, err)
		assert.Equal(t, `unknown field "multi"`, err.Error())
	})

	t.Run("rejects label instead of name", func(t *testing.T) {
		t.Parallel()
		var s FieldSet
		err := yaml.Unmarshal([]byte(`
fields:
  - label: hosts
    description: Hosts.
`), &s)
		require.Error(t, err)
		assert.Equal(t, `unknown field "label" (did you mean "name"?)`, err.Error())
	})
}

func TestFieldSpecEffectiveMaxValues(t *testing.T) {
	t.Parallel()

	assert.Equal(t, DefaultFieldMaxValues, FieldSpec{}.EffectiveMaxValues())
	three := 3
	assert.Equal(t, 3, FieldSpec{MaxValues: &three}.EffectiveMaxValues())
}

func TestFieldSpecCompilePattern(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		pattern string
		value   string
		want    bool
	}{
		{name: "unanchored pattern must match whole value", pattern: `[a-z]+`, value: "abc", want: true},
		{name: "unanchored pattern rejects partial match", pattern: `[a-z]+`, value: "abc-1", want: false},
		{name: "author anchors are fine", pattern: `^[a-z]+$`, value: "abc", want: true},
		{name: "alternation is anchored as a whole", pattern: `foo|bar`, value: "foobar", want: false},
		{name: "alternation matches one branch", pattern: `foo|bar`, value: "bar", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			re, err := FieldSpec{Pattern: tt.pattern}.CompilePattern()
			require.NoError(t, err)
			require.NotNil(t, re)
			assert.Equal(t, tt.want, re.MatchString(tt.value))
		})
	}

	t.Run("no pattern returns nil", func(t *testing.T) {
		t.Parallel()
		re, err := FieldSpec{}.CompilePattern()
		require.NoError(t, err)
		assert.Nil(t, re)
	})

	t.Run("invalid RE2 fails", func(t *testing.T) {
		t.Parallel()
		_, err := FieldSpec{Pattern: `(?<=a)b`}.CompilePattern()
		require.Error(t, err)
	})
}

func TestFieldSetApplicableFields(t *testing.T) {
	t.Parallel()

	set := FieldSet{Fields: []FieldSpec{
		{Name: "hosts", Description: "Hosts."},
		{Name: "services", Description: "Services.", RequiredLabels: []string{"action"}},
		{Name: "tickets", Description: "Tickets.", RequiredLabels: []string{"watch", "action"}},
	}}
	names := func(fields []FieldSpec) []string {
		out := []string{}
		for _, f := range fields {
			out = append(out, f.Name)
		}
		return out
	}

	tests := []struct {
		name   string
		labels []string
		want   []string
	}{
		{name: "nil labels keep only unconditional fields", labels: nil, want: []string{"hosts"}},
		{name: "empty labels keep only unconditional fields", labels: []string{}, want: []string{"hosts"}},
		{name: "matching label adds gated fields in config order", labels: []string{"action"}, want: []string{"hosts", "services", "tickets"}},
		{name: "any one required label is enough", labels: []string{"watch"}, want: []string{"hosts", "tickets"}},
		{name: "labels compare case-insensitively", labels: []string{"ACTION"}, want: []string{"hosts", "services", "tickets"}},
		{name: "unrelated label", labels: []string{"noise"}, want: []string{"hosts"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, names(set.ApplicableFields(tt.labels)))
		})
	}

	t.Run("no field applies", func(t *testing.T) {
		t.Parallel()
		gated := FieldSet{Fields: []FieldSpec{{Name: "users", Description: "Users.", RequiredLabels: []string{"ban"}}}}
		assert.Empty(t, gated.ApplicableFields([]string{"watch"}))
	})
}

func TestResolveFieldSet(t *testing.T) {
	t.Parallel()

	catalog := map[string]FieldSet{
		"incident": {Fields: []FieldSpec{{Name: "hosts", Description: "Hosts."}}},
		"security": {Fields: []FieldSpec{{Name: "users", Description: "Users."}}},
	}

	tests := []struct {
		name     string
		layers   []string
		wantName string // field name of the resolved set; empty → nil set
		wantErr  string
	}{
		{name: "no layers", layers: nil},
		{name: "all empty", layers: []string{"", ""}},
		{name: "defaults only", layers: []string{"incident", ""}, wantName: "hosts"},
		{name: "chain overrides defaults", layers: []string{"incident", "security"}, wantName: "users"},
		{name: "chain only", layers: []string{"", "security"}, wantName: "users"},
		{name: "none on chain turns defaults off", layers: []string{"incident", FieldSetNone}},
		{name: "unknown selector", layers: []string{"", "ghost"}, wantErr: `unknown field set "ghost"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ResolveFieldSet(catalog, tt.layers...)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Equal(t, tt.wantErr, err.Error())
				return
			}
			require.NoError(t, err)
			if tt.wantName == "" {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Len(t, got.Fields, 1)
			assert.Equal(t, tt.wantName, got.Fields[0].Name)
		})
	}

	t.Run("result does not alias the catalog", func(t *testing.T) {
		t.Parallel()
		got, err := ResolveFieldSet(catalog, "incident")
		require.NoError(t, err)
		got.Fields[0].Name = "mutated"
		assert.Equal(t, "hosts", catalog["incident"].Fields[0].Name)
	})
}
