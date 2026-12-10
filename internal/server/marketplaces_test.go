package server

import (
	"bytes"
	"encoding/pem"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"duckyard/internal/model"
)

func gitFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFixture(t *testing.T, path string, contents []byte) {
	t.Helper()
	if err := os.WriteFile(path, contents, 0600); err != nil {
		t.Fatal(err)
	}
}

func newMarketplaceRepository(t *testing.T, name, port, probe string, initOptions ...string) (string, string, string) {
	t.Helper()
	dir := t.TempDir()
	gitFixture(t, dir, append([]string{"init", "--initial-branch=main", "--template="}, initOptions...)...)
	path := filepath.Join(dir, "packages", "bark")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	readBuiltin := func(name string) []byte {
		raw, err := os.ReadFile(filepath.Join("../../catalog/whoami", name))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	app := strings.NewReplacer("id: whoami", "id: bark", "name: Whoami", "name: Bark", "8081", port, "path: /", "path: "+probe).Replace(string(readBuiltin("app.yaml")))
	writeFixture(t, filepath.Join(path, "app.yaml"), []byte(app))
	compose := append(readBuiltin("compose.yaml"), []byte("      MARKETPLACE_SNAPSHOT: "+strings.TrimPrefix(probe, "/")+"\n")...)
	writeFixture(t, filepath.Join(path, "compose.yaml"), compose)
	writeFixture(t, filepath.Join(dir, "marketplace.yaml"), []byte("name: "+name+"\npackages: [packages/bark]\n"))
	gitFixture(t, dir, "add", ".")
	gitFixture(t, dir, "commit", "-m", "initial package")
	return dir, (&url.URL{Scheme: "file", Path: dir}).String(), gitFixture(t, dir, "rev-parse", "HEAD")
}

func TestMarketplaceSnapshotsAndAgentTasks(t *testing.T) {
	f := newFixture(t)
	leftDir, leftURL, oldCommit := newMarketplaceRepository(t, "Left", "8211", "/old")
	rightDir, rightURL, rightCommit := newMarketplaceRepository(t, "Right", "8212", "/right")
	gitFixture(t, rightDir, "tag", "-am", "release", "release")
	add := func(repositoryURL, ref string) marketplace {
		t.Helper()
		return extract[marketplace](t, f.request(f.client, true, "POST", "/marketplaces",
			map[string]string{"repositoryUrl": repositoryURL, "ref": ref}, "", 201))
	}
	f.request(f.client, false, "GET", "/marketplaces", nil, "", 401)
	f.request(f.client, true, "POST", "/marketplaces", map[string]string{"repositoryUrl": "https://user:secret@example.invalid/repo"}, "", 422)
	left := add(leftURL, "main")
	right := add(rightURL, "refs/tags/release")
	pinned := add(rightURL, rightCommit)
	if left.ID == right.ID || left.Commit != oldCommit || right.Commit != rightCommit || pinned.Commit != rightCommit {
		t.Fatalf("unexpected source identity or Git commits: %+v %+v %+v", left, right, pinned)
	}
	f.request(f.client, true, "DELETE", "/marketplaces/"+pinned.ID, nil, "", 204)
	apps := extract[[]catalogApp](t, f.request(f.client, true, "GET", "/apps", nil, "", 200))
	if len(apps) != 3 || apps[0].Source.ID != builtinSource.ID || apps[1].Source.ID != left.ID || apps[2].Source.ID != right.ID {
		t.Fatalf("unexpected Catalog: %+v", apps)
	}
	if items := extract[[]model.Instance](t, f.request(f.client, true, "GET", "/instances", nil, "", 200)); len(items) != 0 {
		t.Fatalf("registration created instances: %+v", items)
	}
	if items := extract[[]model.Operation](t, f.request(f.client, true, "GET", "/operations", nil, "", 200)); len(items) != 0 {
		t.Fatalf("registration queued operations: %+v", items)
	}
	getApp := func(sourceID, version string, status int) []byte {
		t.Helper()
		return f.request(f.client, true, "GET", "/apps/bark?sourceId="+sourceID+"&version="+version, nil, "", status)
	}
	if got := extract[catalogApp](t, getApp(right.ID, "1.0.0", 200)); got.Source.Commit != rightCommit || got.Manifest.Spec.Health.Path != "/right" {
		t.Fatalf("wrong source detail: %+v", got)
	}
	getApp("", "1.0.0", 404)
	getApp(left.ID, "", 400)
	getApp(left.ID, "1.1.0", 404)

	host, cert := f.enroll("Marketplace Host")
	builtinPin := map[string]string{
		"appId": "whoami", "instanceId": "builtin-with-pin", "hostId": host, "expectedSourceCommit": oldCommit,
	}
	if problem := extract[apiError](t, f.request(f.client, true, "POST", "/instances", builtinPin, "", 422)); problem.Code != "INVALID_EXPECTED_SOURCE_COMMIT" {
		t.Fatalf("commit pin for a built-in package returned %+v", problem)
	}
	client := f.tlsClient(cert)
	f.request(client, false, "GET", "/agent/operations/next", nil, "", 204)

	install := func(id, sourceID, version string, port ...int) string {
		t.Helper()
		in := installRequest{SourceID: sourceID, AppID: "bark", Version: version, InstanceID: id, HostID: host}
		if len(port) > 0 {
			in.Config = map[string]any{"HOST_PORT": port[0]}
		}
		raw := f.request(f.client, true, "POST", "/instances", in, "install-"+id, 202)
		return extract[map[string]string](t, raw)["operationId"]
	}
	finish := func(opID, state string) model.Task {
		t.Helper()
		task := extract[model.Task](t, f.request(client, false, "GET", "/agent/operations/next", nil, "", 200))
		if task.OperationID != opID || task.Deployment.HostID != host {
			t.Fatalf("wrong Agent task: %+v", task)
		}
		report := &model.InstanceReport{Generation: task.Deployment.Generation, DeploymentID: task.Deployment.ID, State: state, Health: "unknown"}
		f.request(client, false, "POST", "/agent/operations/"+opID+"/complete",
			model.TaskResult{Generation: task.Deployment.Generation, Success: true, Report: report}, "", 204)
		return task
	}
	checkSnapshot := func(task model.Task, sourceID, commit, probe string, port int) {
		t.Helper()
		rel, err := scanJSON[release](f.server.store.db.QueryRow("SELECT body FROM releases WHERE id=?", task.ReleaseID))
		if err != nil {
			t.Fatal(err)
		}
		expectedEnvironment := strings.TrimPrefix(probe, "/")
		service := task.Plan.Compose.Services["web"]
		env := service.Environment["MARKETPLACE_SNAPSHOT"].Literal
		if rel.Source == nil || rel.Source.ID != sourceID || rel.Source.Commit != commit ||
			task.Plan.Health.Path != probe || task.Plan.Health.Port != port ||
			service.Ports[0].Published != port || env == nil || *env != expectedEnvironment ||
			!bytes.Contains(rel.AppYAML, []byte(probe)) || !bytes.Contains(rel.ComposeYAML, []byte(`"MARKETPLACE_SNAPSHOT":"`+expectedEnvironment+`"`)) {
			t.Fatalf("package snapshot mismatch: source=%+v plan=%+v", rel.Source, task.Plan)
		}
		t.Logf("task %s: source=%s commit=%s probe=%s port=%d", task.Type, rel.Source.Name, commit, probe, port)
	}
	checkSnapshot(finish(install("bark-right", right.ID, "1.0.0"), "running"), right.ID, rightCommit, "/right", 8212)

	appPath := filepath.Join(leftDir, "packages", "bark", "app.yaml")
	app, err := os.ReadFile(appPath)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, appPath, []byte(strings.NewReplacer("/old", "/new", "8211", "8221").Replace(string(app))))
	newPath := filepath.Join(leftDir, "packages", "bark-next")
	if err := os.Mkdir(newPath, 0700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(newPath, "app.yaml"), bytes.Replace(app, []byte("1.0.0"), []byte("1.1.0"), 1))
	compose, err := os.ReadFile(filepath.Join(leftDir, "packages", "bark", "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(newPath, "compose.yaml"), compose)
	writeFixture(t, filepath.Join(leftDir, "packages", "bark", "compose.yaml"),
		bytes.Replace(compose, []byte("MARKETPLACE_SNAPSHOT: old"), []byte("MARKETPLACE_SNAPSHOT: new"), 1))
	writeFixture(t, filepath.Join(leftDir, "marketplace.yaml"), []byte("name: Left\npackages: [packages/bark, packages/bark-next]\n"))
	gitFixture(t, leftDir, "add", ".")
	gitFixture(t, leftDir, "commit", "-m", "new catalog snapshot")
	newCommit := gitFixture(t, leftDir, "rev-parse", "HEAD")

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(filepath.Dir(realGit), filepath.Join(bin, "real-bin")); err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(bin, "git")
	writeFixture(t, wrapper, []byte(`#!/bin/sh
set -eu
dir=$(dirname "$0")
if [ "$1" = fetch ] && [ -f "$dir/hold" ]; then
  touch "$dir/ready"
  while [ -f "$dir/hold" ]; do sleep 0.02; done
fi
exec "$dir/real-bin/git" "$@"
`))
	if err := os.Chmod(wrapper, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	hold := filepath.Join(bin, "hold")
	writeFixture(t, hold, nil)
	defer os.Remove(hold)
	syncPath := "/marketplaces/" + left.ID + "/sync"
	done := make(chan []byte, 1)
	go func() {
		defer close(done)
		done <- f.request(f.client, true, "POST", syncPath, nil, "", 200)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(bin, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sync did not reach Git fetch")
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.request(f.client, true, "POST", syncPath, nil, "", 409)
	pinnedInstall := map[string]string{
		"sourceId": left.ID, "appId": "bark", "version": "1.0.0", "instanceId": "bark-during-sync",
		"hostId": host, "expectedSourceCommit": oldCommit,
	}
	const pinnedKey = "install-bark-during-sync"
	pinnedOp := extract[map[string]string](t, f.request(f.client, true, "POST", "/instances", pinnedInstall, pinnedKey, 202))["operationId"]
	checkSnapshot(finish(pinnedOp, "running"), left.ID, oldCommit, "/old", 8211)
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	if m := extract[marketplace](t, <-done); m.Commit != newCommit {
		t.Fatalf("sync resolved wrong commit: %+v", m)
	}
	replay := extract[map[string]string](t, f.request(f.client, true, "POST", "/instances", pinnedInstall, pinnedKey, 202))
	if replay["operationId"] != pinnedOp || replay["status"] != "succeeded" {
		t.Fatalf("expected the original completed operation on replay: %+v", replay)
	}
	pinnedInstall["expectedSourceCommit"] = newCommit
	conflict := extract[apiError](t, f.request(f.client, true, "POST", "/instances", pinnedInstall, pinnedKey, 409))
	if conflict.Code != "IDEMPOTENCY_CONFLICT" {
		t.Fatalf("expected a changed commit to conflict on replay: %+v", conflict)
	}

	pinnedInstall["instanceId"] = "bark-after-sync"
	pinnedInstall["expectedSourceCommit"] = oldCommit
	const refreshedKey = "install-bark-after-sync"
	stale := extract[apiError](t, f.request(f.client, true, "POST", "/instances", pinnedInstall, refreshedKey, 409))
	if stale.Code != "CATALOG_SNAPSHOT_CHANGED" {
		t.Fatalf("stale snapshot returned %+v", stale)
	}
	f.request(f.client, true, "GET", "/instances/bark-after-sync", nil, "", 404)
	pinnedInstall["expectedSourceCommit"] = newCommit
	currentOp := extract[map[string]string](t, f.request(f.client, true, "POST", "/instances", pinnedInstall, refreshedKey, 202))["operationId"]
	checkSnapshot(finish(currentOp, "running"), left.ID, newCommit, "/new", 8221)

	writeFixture(t, filepath.Join(newPath, "compose.yaml"), []byte("services: [invalid]\n"))
	gitFixture(t, leftDir, "add", ".")
	gitFixture(t, leftDir, "commit", "-m", "invalid package")
	failed := extract[apiError](t, f.request(f.client, true, "POST", syncPath, nil, "", 422))
	if failed.Code != "MARKETPLACE_SYNC_FAILED" || !strings.Contains(failed.Detail, "packages/bark-next: compose.yaml") {
		t.Fatalf("sync did not report the package error: %+v", failed)
	}
	t.Logf("sync failure: %s", failed.Detail)
	f.stop()
	f.start()
	client = f.tlsClient(cert)
	sources := extract[[]marketplace](t, f.request(f.client, true, "GET", "/marketplaces", nil, "", 200))
	if len(sources) != 2 || sources[0].ID != left.ID || sources[0].Commit != newCommit || sources[0].SyncError != failed.Detail {
		t.Fatalf("restart lost the last valid snapshot or the sync error: %+v", sources)
	}
	// The 1.1.0 snapshot defaults to the Host port that bark-during-sync holds.
	checkSnapshot(finish(install("bark-new-version", left.ID, "1.1.0", 8231), "running"), left.ID, newCommit, "/old", 8231)

	f.request(f.client, true, "DELETE", "/marketplaces/"+left.ID, nil, "", 204)
	getApp(left.ID, "1.0.0", 404)
	gitFixture(t, rightDir, "tag", "-d", "release")
	fetchFailure := extract[apiError](t, f.request(f.client, true, "POST", "/marketplaces/"+right.ID+"/sync", nil, "", 422))
	if fetchFailure.Code != "MARKETPLACE_SYNC_FAILED" || !strings.Contains(fetchFailure.Detail, "the repository does not have Git ref \"refs/tags/release\"") {
		t.Fatalf("sync did not report the Git error: %+v", fetchFailure)
	}
	t.Logf("fetch failure: %s", fetchFailure.Detail)
	getApp(right.ID, "1.0.0", 200)
	const instance = "/instances/bark-during-sync"
	for _, action := range []string{"stop", "start"} {
		raw := f.request(f.client, true, "POST", instance+"/actions", map[string]string{"action": action}, "", 202)
		state := map[string]string{"stop": "stopped", "start": "running"}[action]
		finish(extract[map[string]string](t, raw)["operationId"], state)
	}
	raw := f.request(f.client, true, "PATCH", instance+"/config", map[string]any{
		"expectedRevision": 1, "config": map[string]any{"HOST_PORT": 8241},
	}, "", 202)
	task := finish(extract[map[string]string](t, raw)["operationId"], "running")
	checkSnapshot(task, left.ID, oldCommit, "/old", 8241)
}

func TestMarketplaceUsesSeparateGitCredentials(t *testing.T) {
	dir, _, commit := newMarketplaceRepository(t, "Private", "8211", "/ping")
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	backend := &cgi.Handler{
		Path: git,
		Args: []string{"http-backend"},
		Env: []string{
			"GIT_PROJECT_ROOT=" + filepath.Dir(dir),
			"GIT_HTTP_EXPORT_ALL=1",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=" + os.DevNull,
		},
	}
	const testUser, testCredential = "market-reader", "market-test-password"
	var rejectAuthenticated atomic.Bool
	remote := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, password, ok := r.BasicAuth(); !ok || user != testUser || password != testCredential {
			w.Header().Set("WWW-Authenticate", `Basic realm="Private Git fixture"`)
			w.WriteHeader(401)
			return
		}
		if rejectAuthenticated.Load() {
			http.Error(w, "Git fixture diagnostic: "+testCredential, http.StatusForbidden)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	defer remote.Close()

	dedicated := t.TempDir()
	cert := filepath.Join(dedicated, "tls.pem")
	writeFixture(t, cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: remote.Certificate().Raw}))
	repoURL := remote.URL + "/" + filepath.Base(dir)
	trust := "[http]\n  sslCAInfo = " + cert + "\n"
	scopedCredential := func(helperPath string) string {
		return "[credential \"" + repoURL + "\"]\n  useHttpPath = true\n  helper = store --file=" + helperPath + "\n"
	}
	credentials := filepath.Join(dedicated, "credentials")
	withCredential := strings.Replace(repoURL, "https://", "https://"+testUser+":"+testCredential+"@", 1)
	writeFixture(t, credentials, []byte(withCredential+"\n"))
	// A Server must not consult ambient Git configuration or an ambient helper.
	ambientConfig := filepath.Join(dedicated, "ambient.config")
	writeFixture(t, ambientConfig, []byte(trust+scopedCredential(credentials)))
	t.Setenv("GIT_CONFIG_GLOBAL", ambientConfig)

	f := newFixture(t)
	post := func(status int) []byte {
		t.Helper()
		return f.request(f.client, true, "POST", "/marketplaces", map[string]string{"repositoryUrl": repoURL}, "", status)
	}
	f.stop()
	f.config.MarketplaceGitConfig = filepath.Join(dedicated, "marketplace.config")
	writeFixture(t, f.config.MarketplaceGitConfig, []byte(trust))
	f.start()
	failed := extract[apiError](t, post(422))
	if failed.Code != "MARKETPLACE_IMPORT_FAILED" || !strings.Contains(failed.Detail, "Git authentication or authorization failed") {
		t.Fatalf("unexpected Git authorization error: %+v", failed)
	}
	if sources := extract[[]marketplace](t, f.request(f.client, true, "GET", "/marketplaces", nil, "", 200)); len(sources) != 0 {
		t.Fatalf("failed import registered a source: %+v", sources)
	}

	writeFixture(t, f.config.MarketplaceGitConfig, []byte(trust+scopedCredential(credentials)))
	raw := post(201)
	m := extract[marketplace](t, raw)
	if m.Commit != commit || m.RepositoryURL != repoURL || bytes.Contains(raw, []byte(testCredential)) {
		t.Fatalf("unexpected private source: commit=%s url=%s", m.Commit, m.RepositoryURL)
	}
	rejectAuthenticated.Store(true)
	raw = f.request(f.client, true, "POST", "/marketplaces/"+m.ID+"/sync", nil, "", 422)
	if bytes.Contains(raw, []byte(testCredential)) {
		t.Error("upstream diagnostic leaked the test credential in the API response")
	}
	raw = f.request(f.client, true, "GET", "/marketplaces", nil, "", 200)
	if bytes.Contains(raw, []byte(testCredential)) {
		t.Error("upstream diagnostic leaked the test credential in the persisted sync error")
	}
}

func TestMarketplaceShortRefKeepsItsNamespace(t *testing.T) {
	f := newFixture(t)
	dir, repoURL, initial := newMarketplaceRepository(t, "Branch", "8211", "/ping")
	add := func(status int) []byte {
		t.Helper()
		return f.request(f.client, true, "POST", "/marketplaces", map[string]string{"repositoryUrl": repoURL, "ref": "main"}, "", status)
	}
	first := extract[marketplace](t, add(201))
	gitFixture(t, dir, "tag", "main")
	gitFixture(t, dir, "commit", "--allow-empty", "-m", "advance main")
	advanced := gitFixture(t, dir, "rev-parse", "HEAD")

	synced := extract[marketplace](t, f.request(f.client, true, "POST", "/marketplaces/"+first.ID+"/sync", nil, "", 200))
	if synced.Commit != advanced || synced.Ref != "refs/heads/main" || synced.Commit == initial {
		t.Fatalf("sync changed the short branch selector: ref=%q commit=%s", synced.Ref, synced.Commit)
	}
	ambiguous := extract[apiError](t, add(422))
	if !strings.Contains(ambiguous.Detail, "refs/heads/main") || !strings.Contains(ambiguous.Detail, "refs/tags/main") {
		t.Fatalf("ambiguous ref requires explicit choices: %+v", ambiguous)
	}
}

func TestMarketplaceSSHUsesServerSSHEnvironment(t *testing.T) {
	f := newFixture(t)
	repo, _, commit := newMarketplaceRepository(t, "SSH", "8211", "/ping")
	home, name := filepath.Dir(repo), filepath.Base(repo)
	parent := t.TempDir()
	gitFixture(t, parent, "init", "--bare", "--template=")
	gitFixture(t, parent, "config", "--local", "core.sshCommand", "mock-ambient-ssh")
	t.Setenv("TMPDIR", parent)
	dir := t.TempDir()
	// The fake SSH serves the remote command locally from home, as sshd would
	// for the login user, and records whether it could reach a terminal. The
	// probe uses true, not the special built-in ":", whose failed redirection
	// makes POSIX shells such as dash exit.
	writeFixture(t, filepath.Join(dir, "ssh"), []byte(`#!/bin/sh
dir=$(dirname "$0")
printf '%s\n' "$@" > "$dir/ssh-args"
if true 2>/dev/null </dev/tty; then : > "$dir/ssh-tty"; fi
for last; do :; done
eval "set -- $last"
cd '`+home+`' && exec env -u GIT_DIR git upload-pack "$2"
`))
	writeFixture(t, filepath.Join(dir, "override"), []byte("#!/bin/sh\n: > \"$(dirname \"$0\")/override-called\"\nexit 1\n"))
	for _, script := range []string{"ssh", "override"} {
		if err := os.Chmod(filepath.Join(dir, script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	post := func(repositoryURL string, status int) []byte {
		t.Helper()
		return f.request(f.client, true, "POST", "/marketplaces", map[string]string{"repositoryUrl": repositoryURL}, "", status)
	}

	for _, address := range []string{"git@example.invalid:" + name, "ssh://git@example.invalid" + repo} {
		source := extract[marketplace](t, post(address, 201))
		args, err := os.ReadFile(filepath.Join(dir, "ssh-args"))
		if err != nil || source.Commit != commit || source.RepositoryURL != address || !strings.Contains(string(args), "git@example.invalid\n") {
			t.Fatalf("%s: SSH fetch went wrong: source=%+v args=%q err=%v", address, source, args, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "ssh-tty")); !os.IsNotExist(err) {
		t.Errorf("SSH could open a terminal for prompts or its marker could not be checked: %v", err)
	}
	for _, address := range []string{"example.invalid:" + name, "git@example.invalid:", "git@example.invalid:" + name + "#main", "./git@example.invalid:" + name} {
		if failed := extract[apiError](t, post(address, 422)); failed.Code != "INVALID_REPOSITORY_URL" {
			t.Errorf("%s: expected an invalid address, got %+v", address, failed)
		}
	}

	t.Setenv("GIT_SSH_COMMAND", filepath.Join(dir, "override"))
	post("git@example.invalid:"+name, 422)
	if _, err := os.Stat(filepath.Join(dir, "override-called")); err != nil {
		t.Errorf("GIT_SSH_COMMAND from the Server environment was not used: %v", err)
	}
	os.Unsetenv("GIT_SSH_COMMAND")

	f.stop()
	f.config.MarketplaceGitConfig = filepath.Join(dir, "marketplace.config")
	writeFixture(t, f.config.MarketplaceGitConfig, []byte("[url \"ssh://example.invalid/\"]\n  insteadOf = https://example.invalid/\n"))
	f.start()
	if err := os.Remove(filepath.Join(dir, "ssh-args")); err != nil {
		t.Fatal(err)
	}
	if failed := extract[apiError](t, post("https://example.invalid/repo", 422)); !strings.Contains(failed.Detail, "Git transport") {
		t.Errorf("expected the URL transport to be enforced: %s", failed.Detail)
	}
	if _, err := os.Stat(filepath.Join(dir, "ssh-args")); !os.IsNotExist(err) {
		t.Errorf("a rewritten HTTPS address reached SSH or its marker could not be checked: %v", err)
	}
}

func TestMarketplaceUsesRepositoryObjectFormat(t *testing.T) {
	f := newFixture(t)
	_, repoURL, commit := newMarketplaceRepository(t, "SHA-256", "8211", "/ping", "--object-format=sha256")
	for _, ref := range []string{"", "main", commit} {
		raw := f.request(f.client, true, "POST", "/marketplaces", map[string]string{"repositoryUrl": repoURL, "ref": ref}, "", 201)
		if source := extract[marketplace](t, raw); source.Commit != commit || len(source.Commit) != 64 {
			t.Fatalf("ref %q: expected the SHA-256 commit, got %s", ref, source.Commit)
		}
	}
}
