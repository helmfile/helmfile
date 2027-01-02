package yaml

import (
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/helmfile/helmfile/pkg/runtime"
)

func testYamlMarshal(t *testing.T, GoYamlV3 bool) {
	t.Helper()

	var yamlLibraryName string
	if GoYamlV3 {
		yamlLibraryName = "go.yaml.in/yaml/v3"
	} else {
		yamlLibraryName = "go.yaml.in/yaml/v2"
	}

	v := runtime.GoYamlV3
	runtime.GoYamlV3 = GoYamlV3
	t.Cleanup(func() {
		runtime.GoYamlV3 = v
	})

	tests := []struct {
		Name string `yaml:"name"`
		Info []struct {
			Age        int    `yaml:"age"`
			Address    string `yaml:"address"`
			Annotation string `yaml:"annotation"`
		} `yaml:"info"`

		expected map[string]string
	}{
		{
			Name: "John",
			Info: []struct {
				Age        int    `yaml:"age"`
				Address    string `yaml:"address"`
				Annotation string `yaml:"annotation"`
			}{{
				Age:     20,
				Address: "New York",
				// See:
				// - https://github.com/helmfile/helmfile/discussions/656
				// - https://github.com/helmfile/helmfile/pull/675
				Annotation: "on",
			}},
			expected: map[string]string{
				"go.yaml.in/yaml/v2": "name: John\ninfo:\n- age: 20\n  address: New York\n  annotation: \"on\"\n",
				"go.yaml.in/yaml/v3": "name: John\ninfo:\n  - age: 20\n    address: New York\n    annotation: \"on\"\n",
			},
		},
	}

	for _, tt := range tests {
		actual, err := Marshal(tt)
		require.NoError(t, err)
		require.Equal(t, tt.expected[yamlLibraryName], string(actual))
	}
}

func TestYamlMarshal(t *testing.T) {
	t.Run("with go.yaml.in/yaml/v2", func(t *testing.T) {
		testYamlMarshal(t, true)
	})

	t.Run("with go.yaml.in/yaml/v3", func(t *testing.T) {
		testYamlMarshal(t, false)
	})
}

// decodeAll decodes each document of data with NewDecoder.
func decodeAll[T any](t *testing.T, data string, strict bool) []T {
	t.Helper()

	var docs []T
	decode := NewDecoder([]byte(data), strict)
	for {
		var doc T
		err := decode(&doc)
		if err == io.EOF {
			return docs
		}
		require.NoError(t, err)
		docs = append(docs, doc)
	}
}

func TestDatesAreKeptAsText(t *testing.T) {
	const input = `
date: 2024-01-15
time: 2024-01-15T10:00:00+05:00
spaced: 2024-01-15 10:00:00
quoted: "2024-01-15"
list: &dates [2024-01-15, {day: 2024-1-5}]
alias: *dates
int: 20240115
`
	list := []any{"2024-01-15", map[string]any{"day": "2024-1-5"}}
	want := map[string]any{
		"date":   "2024-01-15",
		"time":   "2024-01-15T10:00:00+05:00",
		"spaced": "2024-01-15 10:00:00",
		"quoted": "2024-01-15",
		"list":   list,
		"alias":  list,
		"int":    20240115,
	}

	v := runtime.GoYamlV3
	runtime.GoYamlV3 = true
	t.Cleanup(func() {
		runtime.GoYamlV3 = v
	})

	t.Run("Unmarshal", func(t *testing.T) {
		var got map[string]any
		require.NoError(t, Unmarshal([]byte(input), &got))
		require.Equal(t, want, got)

		out, err := Marshal(map[string]any{"date": got["date"]})
		require.NoError(t, err)
		require.Equal(t, "date: \"2024-01-15\"\n", string(out))
	})

	for _, strict := range []bool{true, false} {
		t.Run(fmt.Sprintf("NewDecoder strict=%v", strict), func(t *testing.T) {
			got := decodeAll[map[string]any](t, input+"---\ndate: 2024-02-29\n", strict)
			require.Equal(t, []map[string]any{want, {"date": "2024-02-29"}}, got)
		})
	}

	t.Run("explicit tag", func(t *testing.T) {
		var got map[string]any
		require.NoError(t, Unmarshal([]byte("date: !!timestamp 2024-01-15"), &got))
		require.Equal(t, time.Date(2024, 1, 15, 0, 0, 0, 0, time.UTC), got["date"])
	})
}

func TestStrictDecoderReportsUnknownFields(t *testing.T) {
	type release struct {
		Name   string `yaml:"name"`
		Values []any  `yaml:"values"`
	}
	const input = "name: a\nvalues:\n- tag: 2024-01-15\n---\nname: b\nextra: c\n"

	docs := decodeAll[release](t, input, false)
	require.Len(t, docs, 2)
	require.Equal(t, "b", docs[1].Name)

	decode := NewDecoder([]byte(input), true)
	var first, second release
	require.NoError(t, decode(&first))
	require.Equal(t, "a", first.Name)
	require.ErrorContains(t, decode(&second), "field extra not found")
}

func TestUnmarshalEmptyDataLeavesValueUnchanged(t *testing.T) {
	for _, data := range []string{"", "# only a comment\n"} {
		got := map[string]any{"a": 1}
		require.NoError(t, Unmarshal([]byte(data), &got))
		require.Equal(t, map[string]any{"a": 1}, got)
	}
}
