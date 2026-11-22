// Package schemas embeds the JSON Schemas used to validate catalog packages.
package schemas

import (
	"bytes"
	_ "embed"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

//go:embed app.schema.json
var app []byte

//go:embed compose.schema.json
var compose []byte

var appSchema = sync.OnceValues(func() (*jsonschema.Schema, error) {
	return compile("https://homelab.dev/schemas/app.schema.json", app)
})

var composeSchema = sync.OnceValues(func() (*jsonschema.Schema, error) {
	return compile("https://homelab.dev/schemas/compose.schema.json", compose)
})

func ValidateApp(value any) error {
	schema, err := appSchema()
	if err != nil {
		return err
	}
	return schema.Validate(value)
}

func ValidateCompose(value any) error {
	schema, err := composeSchema()
	if err != nil {
		return err
	}
	return schema.Validate(value)
}

func compile(uri string, data []byte) (*jsonschema.Schema, error) {
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource(uri, value); err != nil {
		return nil, err
	}
	return compiler.Compile(uri)
}
