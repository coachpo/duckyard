package apppackage

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func writeMarketplaceFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func commitMarketplace(t *testing.T, dir string) string {
	t.Helper()
	for _, args := range [][]string{{"init", "--quiet", "--template="}, {"add", "--all"}, {"commit", "--quiet", "--allow-empty", "-m", "snapshot"}} {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	return (&url.URL{Scheme: "file", Path: dir}).String()
}

func problemsOf(t *testing.T, err error) Problems {
	t.Helper()
	var problems Problems
	if err != nil && !errors.As(err, &problems) {
		t.Fatalf("unexpected error: %v", err)
	}
	return problems
}

// The working tree check must reach the same verdict as importing the commit.
func TestValidateMarketplaceMatchesGitImport(t *testing.T) {
	app, err := os.ReadFile("../../catalog/whoami/app.yaml")
	if err != nil {
		t.Fatal(err)
	}
	compose, err := os.ReadFile("../../catalog/whoami/compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writePackage := func(name string, app, compose []byte) {
		t.Helper()
		if app != nil {
			writeMarketplaceFile(t, filepath.Join(dir, "packages", name, "app.yaml"), app)
		}
		if compose != nil {
			writeMarketplaceFile(t, filepath.Join(dir, "packages", name, "compose.yaml"), compose)
		}
	}
	writePackage("good", app, compose)
	writePackage("broken", app, []byte("services: [invalid]\n"))
	writePackage("duplicate", app, compose)
	writePackage("missing", app, nil)
	writePackage("file-link", nil, compose)
	writePackage("large", append(bytes.Clone(app), bytes.Repeat([]byte("#"), MaxPackageFileBytes)...), compose)
	if err := os.Symlink("good", filepath.Join(dir, "packages", "dir-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../good/app.yaml", filepath.Join(dir, "packages", "file-link", "app.yaml")); err != nil {
		t.Fatal(err)
	}
	writeMarketplaceFile(t, filepath.Join(dir, "marketplace.yaml"), []byte(`name: Test
packages: [packages/good, packages/broken, packages/duplicate, packages/missing, packages/file-link, packages/dir-link, packages/large, ../outside]
`))
	repositoryURL := commitMarketplace(t, dir)

	local := problemsOf(t, ValidateMarketplace(dir))
	_, fetchErr := FetchMarketplace(context.Background(), repositoryURL, "", "")
	imported := problemsOf(t, fetchErr)
	paths := func(problems Problems) []string {
		var out []string
		for _, problem := range problems {
			out = append(out, problem.Path)
		}
		return out
	}
	want := []string{"packages/broken", "packages/duplicate", "packages/missing/compose.yaml", "packages/file-link/app.yaml",
		"packages/dir-link/app.yaml", "packages/large/app.yaml", "marketplace.yaml"}
	if !slices.Equal(paths(local), want) || !slices.Equal(paths(imported), want) {
		t.Fatalf("problem locations differ:\nlocal:    %q\nimported: %q\nwant:     %q", local, imported, want)
	}
	if local[0] != imported[0] {
		t.Errorf("package errors differ: %q != %q", local[0], imported[0])
	}

	writeMarketplaceFile(t, filepath.Join(dir, "marketplace.yaml"), []byte("name: Test\npackages: [packages/good]\n"))
	repositoryURL = commitMarketplace(t, dir)
	if err := ValidateMarketplace(dir); err != nil {
		t.Fatalf("valid marketplace rejected: %v", err)
	}
	if snapshot, err := FetchMarketplace(context.Background(), repositoryURL, "", ""); err != nil || len(snapshot.Packages) != 1 {
		t.Fatalf("valid marketplace import: %+v %v", snapshot, err)
	}
}

func TestRepositoryProtocol(t *testing.T) {
	for address, want := range map[string]string{
		"https://git.example.invalid/team/apps.git": "https",
		"HTTPS://git.example.invalid/team/apps.git": "https",
		"ssh://git@git.example.invalid/team/apps":   "ssh",
		"git@git.example.invalid:team/apps.git":     "ssh",
		"git@[::1]:apps.git":                        "ssh",
		"file:///srv/apps":                          "file",
	} {
		if got, ok := RepositoryProtocol(address); !ok || got != want {
			t.Errorf("%s: got %q %v, want %q", address, got, ok, want)
		}
	}
	for _, address := range []string{
		"https://user:secret@git.example.invalid/apps", "https://git.example.invalid/apps?ref=main",
		"ssh://git:secret@git.example.invalid/apps", "git.example.invalid:apps", "user:secret@git.example.invalid:apps",
		"git@git.example.invalid:", "@git.example.invalid:apps", "git@:apps", "git@git.example.invalid:apps#main",
		"./git@git.example.invalid:apps", "file://host/srv/apps", "file:relative", "http://git.example.invalid/apps", "/srv/apps",
	} {
		if _, ok := RepositoryProtocol(address); ok {
			t.Errorf("%s: accepted", address)
		}
	}
}
