package wire

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// ValidateBody enforces protocol-level body rules and the common envelope
// shape. Operator-specific schemas remain owned by their contracts.
func ValidateBody(c Contract, body []byte) error {
	if len(body) == 0 {
		if c == Source {
			return fmt.Errorf("source-v1 body is empty")
		}
		return nil
	}
	if bytes.Contains(body, []byte{'\r'}) {
		return fmt.Errorf("body contains CR; physical line endings must be LF")
	}
	if c == Source {
		if err := validateJSON(body); err != nil {
			return err
		}
		return validateSchema(c, body)
	}
	lines := bytes.Split(body, []byte{'\n'})
	for i, line := range lines {
		if len(line) == 0 {
			if i == len(lines)-1 && body[len(body)-1] == '\n' {
				continue
			}
			return fmt.Errorf("blank JSONL record at line %d", i+1)
		}
		if err := validateRecord(c, line); err != nil {
			return fmt.Errorf("JSONL record %d: %w", i+1, err)
		}
	}
	return nil
}

func validateRecord(c Contract, b []byte) error {
	if err := validateJSON(b); err != nil {
		return err
	}
	var v map[string]json.RawMessage
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	if len(v) != 2 {
		return fmt.Errorf("record must contain exactly metadata and data")
	}
	for _, k := range []string{"metadata", "data"} {
		raw, ok := v[k]
		if !ok {
			return fmt.Errorf("record is missing %q", k)
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
			return fmt.Errorf("record %q must be an object", k)
		}
	}
	return validateSchema(c, b)
}

var schemaState struct {
	sync.Once
	schemas map[Contract]*jsonschema.Schema
	err     error
}

//go:embed schemas/*.schema.json
var contractSchemas embed.FS

func validateSchema(c Contract, raw []byte) error {
	schemaState.Do(func() {
		schemaState.schemas = make(map[Contract]*jsonschema.Schema, 3)
		for _, contract := range []Contract{Source, Transform, Sink} {
			path := "schemas/" + string(contract) + "-v1.schema.json"
			contents, err := contractSchemas.ReadFile(path)
			if err != nil {
				schemaState.err = err
				return
			}
			doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(contents))
			if err != nil {
				schemaState.err = err
				return
			}
			uri := "https://github.com/kamichidu/go-tfrelay/contracts/" + string(contract) + "-v1.schema.json"
			compiler := jsonschema.NewCompiler()
			if err := compiler.AddResource(uri, doc); err != nil {
				schemaState.err = err
				return
			}
			schema, err := compiler.Compile(uri)
			if err != nil {
				schemaState.err = err
				return
			}
			schemaState.schemas[contract] = schema
		}
	})
	if schemaState.err != nil {
		return fmt.Errorf("load contract schemas: %w", schemaState.err)
	}
	schema := schemaState.schemas[c]
	if schema == nil {
		return fmt.Errorf("unknown contract schema %q", c)
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	if err := schema.Validate(instance); err != nil {
		return fmt.Errorf("%s-v1 schema validation: %w", c, err)
	}
	return nil
}

func validateJSON(b []byte) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := consumeValue(d); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		if err == nil {
			return fmt.Errorf("trailing JSON value")
		}
		return fmt.Errorf("trailing JSON: %w", err)
	}
	return nil
}

func consumeValue(d *json.Decoder) error {
	t, err := d.Token()
	if err != nil {
		return err
	}
	delim, ok := t.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for d.More() {
			keyToken, err := d.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return fmt.Errorf("object member name is not a string")
			}
			if seen[key] {
				return fmt.Errorf("duplicate object member %q", key)
			}
			seen[key] = true
			if err := consumeValue(d); err != nil {
				return err
			}
		}
		end, err := d.Token()
		if err != nil || end != json.Delim('}') {
			return fmt.Errorf("unterminated JSON object")
		}
	case '[':
		for d.More() {
			if err := consumeValue(d); err != nil {
				return err
			}
		}
		end, err := d.Token()
		if err != nil || end != json.Delim(']') {
			return fmt.Errorf("unterminated JSON array")
		}
	default:
		return fmt.Errorf("unexpected JSON delimiter %q", delim)
	}
	return nil
}

// ConvertFrame changes only frame headers; the contract mandates identity body
// conversion from transform-v1 to sink-v1.
func ConvertFrame(body []byte, from, to Contract) ([]byte, error) {
	if from == to {
		return append([]byte(nil), body...), nil
	}
	if from != Transform || to != Sink {
		return nil, fmt.Errorf("unsupported body conversion %s to %s", from, to)
	}
	if err := ValidateBody(from, body); err != nil {
		return nil, err
	}
	return append([]byte(nil), body...), nil
}

// NormalizeJSONLines is used only by compatibility tooling; it does not alter
// JSON contents or their number tokens.
func NormalizeJSONLines(body []byte) []byte { return []byte(strings.TrimSuffix(string(body), "\n")) }
