package controller

import (
	"strings"
	"testing"

	"github.com/codeready-toolchain/tarsy/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testFieldSpecs() []config.FieldSpec {
	two := 2
	return []config.FieldSpec{
		{Name: "hosts", Description: "Hosts.", Pattern: `[a-z0-9]([-a-z0-9.]*[a-z0-9])?`},
		{Name: "services", Description: "Services.", MaxValues: &two},
	}
}

func TestParseFields(t *testing.T) {
	fields := testFieldSpecs()
	tooLong := strings.Repeat("a", config.MaxFieldValueLength+1)
	atLimit := strings.Repeat("a", config.MaxFieldValueLength)

	tests := []struct {
		name    string
		text    string
		want    map[string][]string
		wantErr string
		// errPrefix: wantErr is our prefix; the rest is encoding/json text.
		errPrefix bool
	}{
		{
			name: "plain object",
			text: `{"hosts": ["node-1.example"], "services": ["checkout", "payments"]}`,
			want: map[string][]string{"hosts": {"node-1.example"}, "services": {"checkout", "payments"}},
		},
		{
			name: "empty object",
			text: `{}`,
			want: map[string][]string{},
		},
		{
			name: "surrounding whitespace",
			text: "\n\n  {\"hosts\": [\"a\"]}  \n",
			want: map[string][]string{"hosts": {"a"}},
		},
		{
			name: "json code fence",
			text: "```json\n{\"hosts\": [\"a\"]}\n```",
			want: map[string][]string{"hosts": {"a"}},
		},
		{
			name: "bare code fence",
			text: "```\n{\"hosts\": [\"a\"]}\n```",
			want: map[string][]string{"hosts": {"a"}},
		},
		{
			name: "keys match case-insensitively and store the canonical name",
			text: `{"Hosts": ["a"], "SERVICES": ["b"]}`,
			want: map[string][]string{"hosts": {"a"}, "services": {"b"}},
		},
		{
			name: "bare string is a one-element list",
			text: `{"services": "checkout"}`,
			want: map[string][]string{"services": {"checkout"}},
		},
		{
			name: "null and empty array mean no values",
			text: `{"hosts": null, "services": []}`,
			want: map[string][]string{},
		},
		{
			name: "values are trimmed and empty strings dropped",
			text: `{"services": ["  checkout ", "", "   "]}`,
			want: map[string][]string{"services": {"checkout"}},
		},
		{
			name: "duplicates are removed keeping first-seen order",
			text: `{"services": ["payments", "checkout", "payments", " checkout"]}`,
			want: map[string][]string{"services": {"payments", "checkout"}},
		},
		{
			name: "dedupe happens before the max_values check",
			text: `{"services": ["a", "b", "a", "b"]}`,
			want: map[string][]string{"services": {"a", "b"}},
		},
		{
			name: "value at the length limit",
			text: `{"services": ["` + atLimit + `"]}`,
			want: map[string][]string{"services": {atLimit}},
		},
		{
			name:    "empty response",
			text:    "  \n",
			wantErr: "the response was empty",
		},
		{
			name:    "prose before the object",
			text:    `Here you go: {"hosts": ["a"]}`,
			wantErr: "the response is not a JSON object",
		},
		{
			name:    "prose after the object",
			text:    `{"hosts": ["a"]} Hope this helps.`,
			wantErr: "the response has text after the JSON object; answer with one JSON object and nothing else",
		},
		{
			name:    "two objects",
			text:    `{"hosts": ["a"]}{"services": ["b"]}`,
			wantErr: "the response has text after the JSON object; answer with one JSON object and nothing else",
		},
		{
			name:    "top-level array",
			text:    `[{"hosts": ["a"]}]`,
			wantErr: "the response is not a JSON object",
		},
		{
			name:      "truncated object",
			text:      `{"hosts": ["a"]`,
			wantErr:   "the response is not valid JSON: ",
			errPrefix: true,
		},
		{
			name:    "unknown key",
			text:    `{"host": ["a"]}`,
			wantErr: `unknown field "host"; allowed: hosts, services`,
		},
		{
			name:    "same field twice under different case",
			text:    `{"hosts": ["a"], "HOSTS": ["b"]}`,
			wantErr: `field "hosts" appears more than once ("hosts" and "HOSTS")`,
		},
		{
			name:    "number value",
			text:    `{"services": 3}`,
			wantErr: `field "services" is a number, expected an array of strings`,
		},
		{
			name:    "object value",
			text:    `{"services": {"name": "a"}}`,
			wantErr: `field "services" is an object, expected an array of strings`,
		},
		{
			name:    "number inside array",
			text:    `{"services": ["a", 2]}`,
			wantErr: `field "services": value 2 is a number, expected a string`,
		},
		{
			name:    "nested array",
			text:    `{"services": [["a"]]}`,
			wantErr: `field "services": value 1 is an array, expected a string`,
		},
		{
			name:    "null inside array",
			text:    `{"services": [null]}`,
			wantErr: `field "services": value 1 is null, expected a string`,
		},
		{
			name:    "pattern mismatch",
			text:    `{"hosts": ["Node_1"]}`,
			wantErr: `field "hosts": value "Node_1" does not match the pattern [a-z0-9]([-a-z0-9.]*[a-z0-9])?`,
		},
		{
			name:    "pattern is a full match",
			text:    `{"hosts": ["node-1 and more"]}`,
			wantErr: `field "hosts": value "node-1 and more" does not match the pattern [a-z0-9]([-a-z0-9.]*[a-z0-9])?`,
		},
		{
			name:    "value too long",
			text:    `{"services": ["` + tooLong + `"]}`,
			wantErr: `field "services": value "` + strings.Repeat("a", 80) + `…" is 257 characters, the limit is 256`,
		},
		{
			name:    "NUL character in an unpatterned value",
			text:    `{"services": ["a\u0000b"]}`,
			wantErr: `field "services": value "a\x00b" contains a NUL character`,
		},
		{
			name:    "too many values",
			text:    `{"services": ["a", "b", "c"]}`,
			wantErr: `field "services" has 3 values, the limit is 2`,
		},
		{
			name:    "one bad value fails the whole response",
			text:    `{"hosts": ["good", "BAD"], "services": ["a"]}`,
			wantErr: `field "hosts": value "BAD" does not match the pattern [a-z0-9]([-a-z0-9.]*[a-z0-9])?`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseFields(tt.text, fields)
			if tt.wantErr != "" {
				require.Error(t, err)
				if tt.errPrefix {
					assert.True(t, strings.HasPrefix(err.Error(), tt.wantErr), err.Error())
				} else {
					assert.Equal(t, tt.wantErr, err.Error())
				}
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParseFields_DefaultMaxValues(t *testing.T) {
	fields := []config.FieldSpec{{Name: "hosts", Description: "Hosts."}}
	values := make([]string, config.DefaultFieldMaxValues+1)
	for i := range values {
		values[i] = `"h` + strings.Repeat("x", i) + `"`
	}

	_, err := ParseFields(`{"hosts": [`+strings.Join(values[:config.DefaultFieldMaxValues], ",")+`]}`, fields)
	require.NoError(t, err)

	_, err = ParseFields(`{"hosts": [`+strings.Join(values, ",")+`]}`, fields)
	require.Error(t, err)
	assert.Equal(t, `field "hosts" has 11 values, the limit is 10`, err.Error())
}
