package yaml

import (
	"bytes"
	"io"
	"reflect"

	v2 "go.yaml.in/yaml/v2"
	v3 "go.yaml.in/yaml/v3"

	"github.com/helmfile/helmfile/pkg/runtime"
)

type Encoder interface {
	Encode(any) error
	Close() error
}

// NewEncoder creates and returns a function that is used to encode a Go object to a YAML document
func NewEncoder(w io.Writer) Encoder {
	if runtime.GoYamlV3 {
		v3Encoder := v3.NewEncoder(w)
		v3Encoder.SetIndent(2)
		return v3Encoder
	}
	return v2.NewEncoder(w)
}

func Marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	yamlEncoder := NewEncoder(&b)
	err := yamlEncoder.Encode(v)
	defer func() {
		_ = yamlEncoder.Close()
	}()
	return b.Bytes(), err
}

// NewDecoder creates and returns a function that is used to decode a YAML document
// contained within the YAML document stream per each call.
// When strict is true, this function ensures that every field found in the YAML document
// to have the corresponding field in the decoded Go struct.
func NewDecoder(data []byte, strict bool) func(any) error {
	if runtime.GoYamlV3 {
		decoder := v3.NewDecoder(bytes.NewReader(data))
		strictDecoder := v3.NewDecoder(bytes.NewReader(data))
		strictDecoder.KnownFields(true)
		return func(v any) error {
			if strict {
				// Decoding a node cannot report unknown fields, so look for
				// them by decoding the same document into a throwaway value.
				if err := strictDecoder.Decode(reflect.New(reflect.TypeOf(v).Elem()).Interface()); err != nil {
					return err
				}
			}
			var doc v3.Node
			if err := decoder.Decode(&doc); err != nil {
				return err
			}
			return decodeNode(&doc, v)
		}
	}

	decoder := v2.NewDecoder(bytes.NewReader(data))
	decoder.SetStrict(strict)

	return func(v any) error {
		return decoder.Decode(v)
	}
}

func Unmarshal(data []byte, v any) error {
	if runtime.GoYamlV3 {
		var doc v3.Node
		if err := v3.Unmarshal(data, &doc); err != nil {
			return err
		}
		// Empty data has no document and leaves v unchanged.
		if doc.IsZero() {
			return nil
		}
		return decodeNode(&doc, v)
	}

	return v2.Unmarshal(data, v)
}

// decodeNode decodes a parsed YAML document into v, with unquoted dates kept as
// the text that was written.
func decodeNode(doc *v3.Node, v any) error {
	keepDatesAsText(doc)
	return doc.Decode(v)
}

// keepDatesAsText makes unquoted dates such as 2024-01-15 decode to strings.
// yaml/v3 would decode them to time.Time when the target is an interface, and
// they would come out as 2024-01-15T00:00:00Z. Helm and yaml/v2 keep the text.
// A value with an explicit !!timestamp tag is left alone.
func keepDatesAsText(n *v3.Node) {
	if n.Kind == v3.ScalarNode && n.Style&v3.TaggedStyle == 0 && n.ShortTag() == "!!timestamp" {
		n.Tag = "!!str"
	}
	for _, child := range n.Content {
		keepDatesAsText(child)
	}
}
