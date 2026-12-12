package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateCommand(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"app.yaml", "compose.yaml"} {
		data, err := os.ReadFile(filepath.Join("../../catalog/whoami", name))
		if err != nil {
			t.Fatal(err)
		}
		write("packages/whoami/"+name, data)
	}
	write("marketplace.yaml", []byte("name: Test\npackages: [packages/whoami]\n"))
	run := func(args ...string) (int, string, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := validate(args, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}

	for _, path := range []string{dir, filepath.Join(dir, "marketplace.yaml")} {
		if code, out, _ := run(path); code != 0 || out != "Validation passed\n" {
			t.Errorf("%s: valid marketplace: %d %q", path, code, out)
		}
	}

	write("marketplace.yaml", []byte("name: Test\npackages: [packages/whoami, packages/missing, ../outside]\n"))
	code, out, _ := run(dir, "--json")
	var result struct {
		Valid    bool
		Problems []struct{ Path, Message string }
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil || code != 1 || result.Valid || len(result.Problems) != 2 ||
		result.Problems[0].Path != "packages/missing/app.yaml" || result.Problems[1].Path != "marketplace.yaml" {
		t.Errorf("invalid marketplace as JSON: %d %s %v", code, out, err)
	}
	if code, out, _ := run(dir); code != 1 || !strings.HasSuffix(out, "\nValidation failed\n") || strings.Count(out, "\n") != 3 {
		t.Errorf("invalid marketplace as text: %d %q", code, out)
	}

	// A second, differently cased key must not hide an invalid package list.
	write("marketplace.yaml", []byte("name: Test\nPackages: [packages/missing]\npackages: []\n"))
	code, out, _ = run(dir, "--json")
	if err := json.Unmarshal([]byte(out), &result); code != 1 || err != nil || result.Valid ||
		len(result.Problems) != 1 || result.Problems[0].Path != "marketplace.yaml" || !strings.Contains(result.Problems[0].Message, "Packages") {
		t.Errorf("ambiguous index keys: %d %s %v", code, out, err)
	}
	write("marketplace.yaml", []byte("name: Test\npackages: []\n"))
	if code, out, _ := run(dir); code != 0 || out != "Validation passed\n" {
		t.Errorf("explicit empty index: %d %q", code, out)
	}

	for _, args := range [][]string{{filepath.Join(dir, "missing")}, {filepath.Join(dir, "packages/whoami/app.yaml")}, {}, {dir, dir}} {
		if code, out, errOut := run(args...); code != 2 || out != "" || errOut == "" {
			t.Errorf("%q: expected an unchecked result on stderr, got %d %q %q", args, code, out, errOut)
		}
	}
}
