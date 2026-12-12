package server

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"duckyard/internal/apppackage"
	"duckyard/internal/model"
)

// Serve the fixture's package files as a second source. The isolated Git
// double uses paths as blob IDs and never contacts a repository.
func addFixtureMarketplace(t *testing.T, f *fixture) marketplace {
	t.Helper()
	root := f.config.CatalogDir
	dirs, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var packages []string
	for _, entry := range dirs {
		if entry.IsDir() {
			packages = append(packages, entry.Name())
		}
	}
	writeFixture(t, filepath.Join(root, "marketplace.yaml"), []byte("name: Offline packages\npackages: ["+strings.Join(packages, ", ")+"]\n"))
	writeFixture(t, filepath.Join(root, "revision"), []byte(strings.Repeat("a", 40)))
	git := filepath.Join(root, "git")
	writeFixture(t, git, []byte(`#!/bin/sh
set -eu
root=${0%/*}
case "$1" in
  check-ref-format|init|fetch) ;;
  ls-remote) printf '%s\trefs/heads/main\n' "$(/bin/cat "$root/revision")" ;;
  rev-parse) /bin/cat "$root/revision" ;;
  --literal-pathspecs)
    test "$2" = ls-tree
    printf '100644 blob %s %s\t%s\000' "$7" "$(/usr/bin/wc -c < "$root/$7")" "$7" ;;
  cat-file) /bin/cat "$root/$3" ;;
  *) exit 1 ;;
esac
`))
	if err := os.Chmod(git, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root)
	input := map[string]string{"repositoryUrl": (&url.URL{Scheme: "file", Path: root}).String(), "ref": "main"}
	return extract[marketplace](t, f.request(f.client, true, "POST", "/marketplaces", input, "", 201))
}

func TestCatalogShowsAgentRequirementsBeforeInstall(t *testing.T) {
	f := newInheritanceFixture(t)
	source := addFixtureMarketplace(t, f)
	type entry struct {
		apppackage.Manifest
		Source                 packageSource `json:"source"`
		RequiresManagedStartup bool          `json:"requiresManagedStartup"`
	}
	apps := extract[[]entry](t, f.request(f.client, true, "GET", "/apps", nil, "", 200))
	if len(apps) != 8 {
		t.Fatalf("got %d packages, want both sources", len(apps))
	}
	for _, app := range apps {
		meta := app.Metadata
		path := "/apps/" + meta.ID + "?sourceId=" + app.Source.ID + "&version=" + meta.Version
		detail := extract[entry](t, f.request(f.client, true, "GET", path, nil, "", 200))
		want := meta.Version == "3.0.0"
		if app.RequiresManagedStartup != want || detail.RequiresManagedStartup != want {
			t.Errorf("%s: list=%t detail=%t want managed startup=%t", path, app.RequiresManagedStartup, detail.RequiresManagedStartup, want)
		}
	}
	host := f.enrollInheritanceHost("Owner")
	host.heartbeat(false, false)
	input := host.input("gated", "3.0.0", "", 18081)
	input.SourceID, input.ExpectedSourceCommit = source.ID, source.Commit
	f.rejectInheritance(input, 409, "AGENT_UPGRADE_REQUIRED", "managed")
	host.heartbeat(false, true)
	task := host.next(nextOperation, host.install(input, ""))
	if !task.Plan.RequiresManagedStartup() {
		t.Fatal("the advertised capability did not match the delivered task")
	}
	host.finish(task, "")
}

func TestInstanceShowsPinnedSourceAfterCatalogRemovalAndConfigChanges(t *testing.T) {
	f := newFixture(t)
	root := f.config.CatalogDir
	compose := filepath.Join(root, "whoami", "compose.yaml")
	base, err := os.ReadFile(compose)
	if err != nil {
		t.Fatal(err)
	}
	// The built-in catalog is already loaded. Distinguish both Git
	// revisions from it and from each other in the actual Agent payload.
	writeFixture(t, compose, append(base, []byte("      SNAPSHOT: revision-a\n")...))
	source := addFixtureMarketplace(t, f)
	checkTask := func(task model.Task) {
		t.Helper()
		value := task.Plan.Compose.Services["web"].Environment["SNAPSHOT"].Literal
		if value == nil || *value != "revision-a" {
			t.Fatalf("%s task did not use the installed package", task.Type)
		}
	}
	host := f.enrollInheritanceHost("Owner")
	view := func(id string, want packageSource, revision int64) {
		t.Helper()
		raw := f.request(f.client, true, "GET", "/instances/"+id, nil, "", 200)
		if bytes.Contains(raw, []byte("test-value")) || bytes.Contains(raw, []byte("composeYaml")) {
			t.Fatal("instance detail exposed sensitive data or the package definition")
		}
		detail := extract[struct {
			model.Instance
			Source packageSource `json:"source"`
		}](t, raw)
		if detail.Source != want || detail.Revision != revision {
			t.Fatalf("%s: got source %+v at revision %d, want %+v at revision %d", id, detail.Source, detail.Revision, want, revision)
		}
	}
	input := host.input("pinned", "1.0.0", "", 18081)
	input.SourceID, input.ExpectedSourceCommit = source.ID, source.Commit
	operation := host.install(input, "pin")
	syncPath := "/marketplaces/" + source.ID + "/sync"
	writeFixture(t, filepath.Join(root, "revision"), []byte(strings.Repeat("b", 40)))
	writeFixture(t, filepath.Join(root, "marketplace.yaml"), []byte("name: Invalid\nPackages: [missing]\npackages: []\n"))
	failed := extract[apiError](t, f.request(f.client, true, "POST", syncPath, nil, "", 422))
	if failed.Code != "MARKETPLACE_SYNC_FAILED" || !strings.Contains(failed.Detail, "Packages") {
		t.Fatalf("ambiguous index returned %s: %s", failed.Code, failed.Detail)
	}
	stored := extract[[]marketplace](t, f.request(f.client, true, "GET", "/marketplaces", nil, "", 200))
	if len(stored) != 1 || stored[0].Commit != source.Commit || !stored[0].SyncedAt.Equal(source.SyncedAt) || stored[0].SyncError != failed.Detail {
		t.Fatal("invalid index replaced the last successful snapshot")
	}
	f.request(f.client, true, "GET", "/apps/whoami?sourceId="+source.ID+"&version=1.0.0", nil, "", 200)
	writeFixture(t, filepath.Join(root, "marketplace.yaml"), []byte("name: Renamed\npackages: [whoami]\n"))
	writeFixture(t, compose, append(base, []byte("      SNAPSHOT: revision-b\n")...))
	newer := extract[marketplace](t, f.request(f.client, true, "POST", syncPath, nil, "", 200))
	if newer.Name != "Renamed" || newer.Commit == source.Commit || newer.SyncError != "" {
		t.Fatal("valid snapshot did not replace the catalog and clear the error")
	}
	stale := input
	stale.InstanceID = "stale"
	f.rejectInheritance(stale, 409, "CATALOG_SNAPSHOT_CHANGED", "")
	if host.install(input, "pin") != operation {
		t.Fatal("replaying an accepted install lost its pinned snapshot")
	}
	view("pinned", source.packageSource, 1)
	f.request(f.client, true, "DELETE", "/marketplaces/"+source.ID, nil, "", 204)
	taskBytes := f.request(host.agent, false, "GET", nextOperation, nil, "", 200)
	if bytes.Contains(taskBytes, []byte(source.Commit)) || bytes.Contains(taskBytes, []byte(source.RepositoryURL)) {
		t.Fatal("the Agent received the Marketplace source")
	}
	installed := extract[model.Task](t, taskBytes)
	checkTask(installed)
	host.finish(installed, "")
	host.finish(host.next(nextOperation, host.install(host.input("builtin", "1.0.0", "", 18082), "")), "")
	view("builtin", builtinSource, 1)
	for _, code := range []string{"AGENT_STORAGE_ERROR", ""} {
		patch := map[string]any{"expectedRevision": 1, "config": map[string]string{"HOSTNAME": "updated"}}
		response := f.request(f.client, true, "PATCH", "/instances/pinned/config", patch, "", 202)
		id := extract[map[string]string](t, response)["operationId"]
		update := host.next(nextOperation, id)
		checkTask(update)
		host.finish(update, code)
		if code != "" {
			view("pinned", source.packageSource, 1)
		}
	}
	view("pinned", source.packageSource, 2)
	host.uninstall("pinned")
	view("pinned", source.packageSource, 2)
}

func TestConfigureReleaseFromExistingSnapshot(t *testing.T) {
	f := newFixture(t)
	host, cert := f.enroll("Host")
	agent := f.tlsClient(cert)
	input := installRequest{AppID: "whoami", InstanceID: "snapshot-app", HostID: host, Config: map[string]any{"API_TOKEN": "test"}}
	f.request(f.client, true, "POST", "/instances", input, "", 202)
	task := extract[model.Task](t, f.request(agent, false, "GET", "/agent/operations/next", nil, "", 200))
	f.request(agent, false, "POST", "/agent/operations/"+task.OperationID+"/complete", model.TaskResult{
		Generation: task.Deployment.Generation, Success: true,
	}, "", 204)

	db := f.server.store.db
	prior, err := scanJSON[release](db.QueryRow("SELECT body FROM releases WHERE id=?", task.ReleaseID))
	if err != nil {
		t.Fatal(err)
	}
	var manifest apppackage.Manifest
	if err := decode(prior.AppYAML, &manifest); err != nil {
		t.Fatal(err)
	}
	encodeSnapshot := func() []byte {
		var out bytes.Buffer
		encoder := json.NewEncoder(&out)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(manifest); err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}
	// Existing JSON snapshots could contain characters that require escapes in YAML.
	manifest.Metadata.Description = "old\u0085  snapshot\u0080"
	manifest.Metadata.Description += strings.Repeat("x", apppackage.MaxPackageFileBytes-len(encodeSnapshot()))
	prior.AppYAML = encodeSnapshot()
	prior.Source = nil
	if len(prior.AppYAML) != apppackage.MaxPackageFileBytes {
		t.Fatal("the old encoder did not produce a snapshot at the size limit")
	}
	if _, err := db.Exec("UPDATE releases SET body=? WHERE id=?", encode(prior), prior.ID); err != nil {
		t.Fatal(err)
	}

	f.request(f.client, true, "PATCH", "/instances/snapshot-app/config", map[string]any{
		"expectedRevision": 1, "config": map[string]any{"HOSTNAME": "new-name"},
	}, "", 202)
	updated := extract[model.Task](t, f.request(agent, false, "GET", "/agent/operations/next", nil, "", 200))
	next, err := scanJSON[release](db.QueryRow("SELECT body FROM releases WHERE id=?", updated.ReleaseID))
	if err != nil {
		t.Fatal(err)
	}
	var nextManifest apppackage.Manifest
	if err := decode(next.AppYAML, &nextManifest); err != nil {
		t.Fatal(err)
	}
	if nextManifest.Metadata.Description != manifest.Metadata.Description || len(next.AppYAML) != apppackage.MaxPackageFileBytes {
		t.Fatal("configuration update changed the saved package description or exceeded the size limit")
	}
	f.request(agent, false, "POST", "/agent/operations/"+updated.OperationID+"/complete", model.TaskResult{
		Generation: updated.Deployment.Generation, Success: true,
	}, "", 204)
	detail := extract[map[string]json.RawMessage](t, f.request(f.client, true, "GET", "/instances/snapshot-app", nil, "", 200))
	if _, ok := detail["source"]; ok || string(detail["revision"]) != "2" {
		t.Fatal("a release with unknown provenance must not borrow a source from the current Catalog")
	}
}
