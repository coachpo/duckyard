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
	"strings"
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
		marketplaceGit(t, dir, args...)
	}
	return (&url.URL{Scheme: "file", Path: dir}).String()
}

func marketplaceGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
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
	writePackage("file-tree", nil, compose)
	writeMarketplaceFile(t, filepath.Join(dir, "packages", "file-tree", "app.yaml", "README"), []byte("not a file"))
	writePackage("large", append(bytes.Clone(app), bytes.Repeat([]byte("#"), MaxPackageFileBytes)...), compose)
	if err := os.Symlink("good", filepath.Join(dir, "packages", "dir-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../good/app.yaml", filepath.Join(dir, "packages", "file-link", "app.yaml")); err != nil {
		t.Fatal(err)
	}
	writeMarketplaceFile(t, filepath.Join(dir, "marketplace.yaml"), []byte(`name: Test
packages: [packages/good, packages/broken, packages/duplicate, packages/missing, packages/file-link, packages/file-tree, packages/dir-link, packages/dir-link/nested, packages/large, ../outside]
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
		"packages/file-tree/app.yaml", "packages/dir-link/app.yaml", "packages/dir-link/nested/app.yaml", "packages/large/app.yaml", "marketplace.yaml"}
	if !slices.Equal(paths(local), want) || !slices.Equal(paths(imported), want) {
		t.Fatalf("problem locations differ:\nlocal:    %q\nimported: %q\nwant:     %q", local, imported, want)
	}
	if local[0] != imported[0] {
		t.Errorf("package errors differ: %q != %q", local[0], imported[0])
	}
	wantFileProblems := Problems{
		{"packages/missing/compose.yaml", "not found in the Git commit"},
		{"packages/file-link/app.yaml", "must be a regular file in the Git commit"},
		{"packages/file-tree/app.yaml", "must be a regular file in the Git commit"},
		{"packages/dir-link/app.yaml", `parent path "packages/dir-link" must be a directory in the Git commit`},
		{"packages/dir-link/nested/app.yaml", `parent path "packages/dir-link" must be a directory in the Git commit`},
	}
	if got := imported[2 : 2+len(wantFileProblems)]; !slices.Equal(got, wantFileProblems) {
		t.Errorf("Git file diagnostics = %q, want %q", got, wantFileProblems)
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

func TestFetchMarketplaceRequiresCommittedIndex(t *testing.T) {
	dir := t.TempDir()
	repositoryURL := commitMarketplace(t, dir)
	writeMarketplaceFile(t, filepath.Join(dir, "marketplace.yaml"), []byte("name: Test\npackages: []\n"))
	if err := ValidateMarketplace(dir); err != nil {
		t.Fatalf("valid working tree rejected: %v", err)
	}
	_, err := FetchMarketplace(t.Context(), repositoryURL, "", "")
	want := Problems{{"marketplace.yaml", "not found in the Git commit"}}
	if got := problemsOf(t, err); !slices.Equal(got, want) {
		t.Fatalf("Git diagnostics = %q, want %q", got, want)
	}
}

func TestFetchMarketplaceRejectsGitlinks(t *testing.T) {
	linked := t.TempDir()
	commitMarketplace(t, linked)
	oid := marketplaceGit(t, linked, "rev-parse", "HEAD")
	for _, test := range []struct {
		name, gitlink string
		want          Problem
	}{
		{"index", "marketplace.yaml", Problem{"marketplace.yaml", "must be a regular file in the Git commit"}},
		{"package file", "packages/linked/nested/app.yaml", Problem{"packages/linked/nested/app.yaml", "must be a regular file in the Git commit"}},
		{"ancestor", "packages/linked", Problem{"packages/linked/nested/app.yaml", `parent path "packages/linked" must be a directory in the Git commit`}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			writeMarketplaceFile(t, filepath.Join(dir, "marketplace.yaml"), []byte("name: Test\npackages: [packages/linked/nested]\n"))
			repositoryURL := commitMarketplace(t, dir)
			marketplaceGit(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+oid+","+test.gitlink)
			marketplaceGit(t, dir, "commit", "--quiet", "-m", "record Gitlink")
			_, err := FetchMarketplace(t.Context(), repositoryURL, "", "")
			if got := problemsOf(t, err); !slices.Equal(got, Problems{test.want}) {
				t.Fatalf("Git diagnostics = %q, want %q", got, test.want)
			}
		})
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
