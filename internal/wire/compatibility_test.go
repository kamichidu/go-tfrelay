package wire_test

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/kamichidu/go-tfrelay/internal/wire"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestVersionedContractSchemasAndFixtures(t *testing.T) {
	root := filepath.Join("schemas")
	fixtures := filepath.Join("..", "..", "testdata", "contracts", "v1")
	for _, contract := range []string{"source", "transform", "sink"} {
		t.Run(contract, func(t *testing.T) {
			schemaPath := filepath.Join(root, contract+"-v1.schema.json")
			compiler := jsonschema.NewCompiler()
			schemaBytes, err := os.ReadFile(schemaPath)
			if err != nil {
				t.Fatal(err)
			}
			schemaDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaBytes))
			if err != nil {
				t.Fatal(err)
			}
			schemaURI := "https://github.com/kamichidu/go-tfrelay/contracts/" + contract + "-v1.schema.json"
			if err := compiler.AddResource(schemaURI, schemaDoc); err != nil {
				t.Fatal(err)
			}
			schema, err := compiler.Compile(schemaURI)
			if err != nil {
				t.Fatal(err)
			}
			ext := ".json"
			if contract != "source" {
				ext = ".jsonl"
			}
			cases := []struct {
				name  string
				valid bool
			}{{"valid", true}, {"invalid", false}}
			if contract == "source" {
				cases = append(cases, struct {
					name  string
					valid bool
				}{"invalid-object-child", false})
			}
			for _, fixture := range cases {
				path := filepath.Join(fixtures, contract, fixture.name+ext)
				file, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer file.Close()
				reader := bufio.NewReader(file)
				line, _, err := reader.ReadLine()
				if err != nil {
					t.Fatal(err)
				}
				instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(line))
				if err != nil {
					t.Fatal(err)
				}
				err = schema.Validate(instance)
				if (err == nil) != fixture.valid {
					t.Fatalf("fixture %s validation error=%v", path, err)
				}
				if fixture.valid {
					body := append(append([]byte(nil), line...), '\n')
					if contract == "source" {
						body = line
					}
					if err := wire.ValidateBody(wire.Contract(contract), body); err != nil {
						t.Fatalf("wire compatibility fixture %s: %v", path, err)
					}
				} else {
					body := append(append([]byte(nil), line...), '\n')
					if contract == "source" {
						body = line
					}
					if err := wire.ValidateBody(wire.Contract(contract), body); err == nil {
						t.Fatalf("runtime accepted invalid fixture %s", path)
					}
				}
			}
		})
	}
}
