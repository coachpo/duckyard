package apppackage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unicode/utf8"

	"duckyard/schemas"

	"gopkg.in/yaml.v3"
)

type Package struct {
	Manifest Manifest `json:"manifest"`

	appYAML     []byte
	composeYAML []byte
	compose     composeTemplate
	fields      map[string]ConfigField
}

func Load(root string) ([]*Package, error) {
	dirs, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var packages []*Package
	versions := make(map[[2]string]bool)
	for _, dir := range dirs {
		if !dir.IsDir() || dir.Name()[0] == '.' {
			continue
		}
		p, err := loadDir(filepath.Join(root, dir.Name()))
		if err != nil {
			return nil, fmt.Errorf("catalog package %s: %w", dir.Name(), err)
		}
		key := [2]string{p.Manifest.Metadata.ID, p.Manifest.Metadata.Version}
		if versions[key] {
			return nil, fmt.Errorf("duplicate package %s %s", key[0], key[1])
		}
		versions[key] = true
		packages = append(packages, p)
	}
	return packages, nil
}

func loadDir(dir string) (*Package, error) {
	app, err := readPackageFile(filepath.Join(dir, "app.yaml"))
	if err != nil {
		return nil, err
	}
	compose, err := readPackageFile(filepath.Join(dir, "compose.yaml"))
	if err != nil {
		return nil, err
	}
	return Parse(app, compose)
}

// MaxPackageFileBytes bounds each source and its normalized snapshot.
const MaxPackageFileBytes = 1 << 20

func readPackageFile(filename string) ([]byte, error) {
	info, err := os.Lstat(filename)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > MaxPackageFileBytes {
		return nil, fmt.Errorf("%s must be a regular YAML file no larger than 1 MiB", filepath.Base(filename))
	}
	return os.ReadFile(filename)
}

func Parse(appYAML, composeYAML []byte) (*Package, error) {
	return parse(appYAML, composeYAML, decodeYAML, true)
}

// ParseSnapshot reopens the normalized JSON documents stored in a Release.
func ParseSnapshot(appJSON, composeJSON []byte) (*Package, error) {
	// A stored release may have supplied a valid override for a port default.
	return parse(appJSON, composeJSON, decodeSnapshot, false)
}

// RequiresManagedStartup reports the Agent capability needed by this package
// without supplying instance configuration or secrets.
func (p *Package) RequiresManagedStartup() bool {
	if len(p.compose.Configs) != 0 {
		return true
	}
	for _, service := range p.compose.Services {
		if requiresManagedStartup(service.Init, service.DependsOn, service.Entrypoint, service.Healthcheck) {
			return true
		}
	}
	return false
}

// SnapshotRequiresManagedStartup reads the capability from a validated
// Catalog snapshot without validating and rendering every package again.
func SnapshotRequiresManagedStartup(composeJSON []byte) (bool, error) {
	var p Package
	if err := decodeJSONDocument(composeJSON, &p.compose); err != nil {
		return false, err
	}
	return p.RequiresManagedStartup(), nil
}

func parse(app, compose []byte, decode func([]byte, any, func(any) error) error, checkPortDefaults bool) (*Package, error) {
	p := &Package{
		fields: make(map[string]ConfigField),
	}
	if err := decode(app, &p.Manifest, schemas.ValidateApp); err != nil {
		return nil, fmt.Errorf("app.yaml: %w", err)
	}
	if err := p.Manifest.validate(); err != nil {
		return nil, fmt.Errorf("app.yaml: %w", err)
	}
	for _, field := range p.Manifest.Spec.Config {
		p.fields[field.Key] = field
	}
	if err := decode(compose, &p.compose, schemas.ValidateCompose); err != nil {
		return nil, fmt.Errorf("compose.yaml: %w", err)
	}
	if err := p.validateTemplate(checkPortDefaults); err != nil {
		return nil, fmt.Errorf("compose.yaml: %w", err)
	}
	var err error
	p.appYAML, err = canonicalSource(p.Manifest)
	if err != nil {
		return nil, err
	}
	p.composeYAML, err = canonicalSource(p.compose)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func canonicalSource(value any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	if out.Len() > MaxPackageFileBytes {
		return nil, fmt.Errorf("normalized package document exceeds 1 MiB")
	}
	return out.Bytes(), nil
}

func needsYAMLEscape(r rune) bool {
	return (r >= '\u007f' && r <= '\u009f') || r == '\ufffe' || r == '\uffff'
}

// YAML rejects these raw JSON characters or treats NEL as a line break.
func escapeYAMLJSON(data []byte) []byte {
	i := bytes.IndexFunc(data, needsYAMLEscape)
	if i < 0 {
		return data
	}
	const hex = "0123456789abcdef"
	escaped := make([]byte, 0, len(data))
	for i >= 0 {
		r, width := utf8.DecodeRune(data[i:])
		escaped = append(escaped, data[:i]...)
		escaped = append(escaped, '\\', 'u', hex[r>>12], hex[(r>>8)&15], hex[(r>>4)&15], hex[r&15])
		data = data[i+width:]
		i = bytes.IndexFunc(data, needsYAMLEscape)
	}
	return append(escaped, data...)
}

// Source returns the normalized JSON snapshots of the package documents.
func (p *Package) Source() (appJSON, composeJSON []byte) {
	return bytes.Clone(p.appYAML), bytes.Clone(p.composeYAML)
}

func (p *Package) Normalize(input map[string]any) (map[string]any, error) {
	for key := range input {
		if _, known := p.fields[key]; !known {
			return nil, fmt.Errorf("configuration contains an undeclared field")
		}
	}
	config := make(map[string]any, len(p.fields))
	for _, f := range p.Manifest.Spec.Config {
		value, supplied := input[f.Key]
		if !supplied {
			if f.Default == nil {
				if f.Required {
					return nil, fmt.Errorf("config %s is required", f.Key)
				}
				continue
			}
			value = f.Default
		}
		value, err := f.normalize(value)
		if err != nil {
			return nil, err
		}
		config[f.Key] = value
	}
	return config, nil
}

func decodeYAML(data []byte, output any, validate func(any) error) error {
	if len(data) > MaxPackageFileBytes {
		return fmt.Errorf("YAML document exceeds 1 MiB")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := decoder.Decode(&doc); errors.Is(err, io.EOF) {
		// An empty or comment-only document has no value.
		return fmt.Errorf("a YAML object is required")
	} else if err != nil {
		return err
	}
	var trailing yaml.Node
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return fmt.Errorf("a single YAML document is required")
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("a YAML object is required")
	}
	value, err := yamlValue(doc.Content[0], 0)
	if err != nil {
		return err
	}
	if validate != nil {
		if err := validate(value); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return decodeJSONDocument(raw, output)
}

func decodeSnapshot(data []byte, output any, validate func(any) error) error {
	if len(data) > MaxPackageFileBytes {
		return fmt.Errorf("package snapshot exceeds 1 MiB")
	}
	var value any
	if err := decodeJSONDocument(data, &value); err != nil {
		return err
	}
	if err := validate(value); err != nil {
		return err
	}
	return decodeJSONDocument(data, output)
}

func decodeJSONDocument(data []byte, output any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if err := decoder.Decode(output); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return fmt.Errorf("a single JSON document is required")
	}
	return nil
}

func yamlValue(node *yaml.Node, depth int) (any, error) {
	if depth > 32 {
		return nil, fmt.Errorf("YAML nesting exceeds 32 levels")
	}
	if node.Anchor != "" || node.Kind == yaml.AliasNode {
		return nil, fmt.Errorf("YAML anchors and aliases are not permitted")
	}
	switch node.Kind {
	case yaml.MappingNode:
		if node.Tag != "!!map" {
			break
		}
		out := make(map[string]any, len(node.Content)/2)
		for idx := 0; idx < len(node.Content); idx += 2 {
			key := node.Content[idx]
			if key.Kind != yaml.ScalarNode || key.Tag != "!!str" || key.Anchor != "" {
				return nil, fmt.Errorf("YAML object keys must be strings")
			}
			if _, exists := out[key.Value]; exists {
				return nil, fmt.Errorf("duplicate YAML key %q", key.Value)
			}
			value, err := yamlValue(node.Content[idx+1], depth+1)
			if err != nil {
				return nil, err
			}
			out[key.Value] = value
		}
		return out, nil
	case yaml.SequenceNode:
		if node.Tag != "!!seq" {
			break
		}
		out := make([]any, 0, len(node.Content))
		for _, child := range node.Content {
			value, err := yamlValue(child, depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, value)
		}
		return out, nil
	case yaml.ScalarNode:
		switch node.Tag {
		case "!!str", "!!int", "!!float", "!!bool":
			var value any
			if err := node.Decode(&value); err != nil {
				return nil, err
			}
			if number, ok := value.(float64); ok {
				return exactYAMLNumber(node, number)
			}
			return value, nil
		}
	}
	return nil, fmt.Errorf("unsupported YAML value on line %d", node.Line)
}
