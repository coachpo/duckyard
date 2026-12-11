package server

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"duckyard/internal/apppackage"
	"duckyard/internal/model"
)

const testPassword = "duckyard-test-admin-password"

type fixture struct {
	t      *testing.T
	config Config
	server *Server
	http   *httptest.Server
	client *http.Client
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	catalog := filepath.Join(t.TempDir(), "catalog")
	appDir := filepath.Join(catalog, "whoami")
	if err := os.MkdirAll(appDir, 0755); err != nil {
		t.Fatal(err)
	}
	app, err := os.ReadFile("../../catalog/whoami/app.yaml")
	if err != nil {
		t.Fatal(err)
	}
	compose, err := os.ReadFile("../../catalog/whoami/compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	app = bytes.Replace(app, []byte("  health:"), []byte("    - key: API_TOKEN\n      label: API token\n      type: secret\n      required: true\n  health:"), 1)
	compose = bytes.Replace(compose, []byte("    environment:\n"), []byte("    environment:\n      TEST_SECRET: ${API_TOKEN}\n"), 1)
	for name, data := range map[string][]byte{"app.yaml": app, "compose.yaml": compose} {
		if err := os.WriteFile(filepath.Join(appDir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	f := &fixture{t: t, config: Config{StateDir: filepath.Join(t.TempDir(), "state"), CatalogDir: catalog, Password: testPassword, OfflineAfter: 10 * time.Second}}
	f.start()
	t.Cleanup(f.stop)
	return f
}

func (f *fixture) start() {
	f.t.Helper()
	app, err := Open(f.config)
	if err != nil {
		f.t.Fatal(err)
	}
	f.server = app
	f.http = httptest.NewUnstartedServer(app)
	f.http.TLS = app.TLSConfig().Clone()
	f.http.StartTLS()
	f.client = f.tlsClient(tls.Certificate{})
}

func (f *fixture) stop() {
	f.http.Close()
	f.server.Close()
}

func (f *fixture) tlsClient(cert tls.Certificate) *http.Client {
	pool := x509.NewCertPool()
	pool.AddCert(f.server.ca.cert)
	cfg := &tls.Config{RootCAs: pool}
	if len(cert.Certificate) > 0 {
		cfg.Certificates = []tls.Certificate{cert}
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}, Timeout: 4 * time.Second}
}

func (f *fixture) request(client *http.Client, admin bool, method, path string, body any, key string, status int) []byte {
	f.t.Helper()
	var data io.Reader
	if body != nil {
		data = bytes.NewReader(encode(body))
	}
	req, err := http.NewRequest(method, f.http.URL+api+path, data)
	if err != nil {
		f.t.Fatal(err)
	}
	if admin {
		req.SetBasicAuth("admin", testPassword)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := client.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	if res.StatusCode != status {
		f.t.Fatalf("%s %s: got %d, want %d: %s", method, path, res.StatusCode, status, raw)
	}
	return raw
}

func extract[T any](t *testing.T, data []byte) T {
	t.Helper()
	var result T
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func newCSR(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		t.Fatal(err)
	}
	return key, string(asPEM("CERTIFICATE REQUEST", der))
}

func (f *fixture) enroll(name string) (string, tls.Certificate) {
	f.t.Helper()
	token := extract[map[string]string](f.t, f.request(f.client, true, "POST", "/hosts/enrollment-tokens", map[string]string{"name": name}, "", 201))["token"]
	key, csr := newCSR(f.t)
	body := map[string]string{"name": name, "token": token, "csr": csr}
	enrolled := extract[map[string]string](f.t, f.request(f.client, false, "POST", "/agent/enroll", body, "", 201))
	retried := extract[map[string]string](f.t, f.request(f.client, false, "POST", "/agent/enroll", body, "", 201))
	if enrolled["hostId"] != retried["hostId"] || enrolled["certificate"] != retried["certificate"] {
		f.t.Fatal("enrollment replay created a new identity")
	}
	_, body["csr"] = newCSR(f.t)
	f.request(f.client, false, "POST", "/agent/enroll", body, "", 409)
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		f.t.Fatal(err)
	}
	cert, err := tls.X509KeyPair([]byte(enrolled["certificate"]), asPEM("EC PRIVATE KEY", der))
	if err != nil {
		f.t.Fatal(err)
	}
	return enrolled["hostId"], cert
}

func TestHostCPUPercentIgnoresInvalidSamples(t *testing.T) {
	f := newFixture(t)
	heartbeat := func(name string, cpu float64, cores int) string {
		t.Helper()
		id, cert := f.enroll(name)
		f.request(f.tlsClient(cert), false, http.MethodPost, "/agent/heartbeat", model.Heartbeat{
			RuntimeStatus: "ready",
			Resources:     model.Resources{CPUCores: cores, CPUPercent: &cpu, DiskTotal: 100},
		}, "", http.StatusNoContent)
		return id
	}
	heartbeat("Idle", 0, 2)
	heartbeat("Busy", 75, 6)
	id := heartbeat("Out of range", -5, 12)
	path := "/hosts/" + id
	host := extract[model.Host](t, f.request(f.client, true, http.MethodGet, path, nil, "", http.StatusOK))
	if host.Resources.CPUPercent != nil || host.ConnectionStatus != "online" || host.RuntimeStatus != "ready" || host.Resources.DiskTotal != 100 {
		t.Errorf("invalid CPU sample affected Host view: %+v", host)
	}
	checkSummary := func() {
		t.Helper()
		total := extract[model.Resources](t, f.request(f.client, true, http.MethodGet, "/system/resources", nil, "", http.StatusOK))
		if total.CPUPercent == nil {
			t.Error("missing weighted CPU sample")
		} else if got := *total.CPUPercent; got != 56.25 {
			t.Errorf("weighted CPU sample = %v, want 56.25", got)
		}
		if total.CPUCores != 20 || total.DiskTotal != 300 {
			t.Errorf("missing Host capacity: %+v", total)
		}
	}
	checkSummary()

	// Simulate an invalid sample persisted by an older Server.
	db := f.server.store.db
	stored, err := scanJSON[model.Host](db.QueryRow("SELECT body FROM hosts WHERE id=?", id))
	if err != nil {
		t.Fatal(err)
	}
	if stored.Resources.CPUPercent != nil {
		t.Errorf("stored invalid CPU sample %v", *stored.Resources.CPUPercent)
	}
	legacyCPU := 120.0
	stored.Resources.CPUPercent = &legacyCPU
	if _, err := db.Exec("UPDATE hosts SET body=? WHERE id=?", encode(stored), id); err != nil {
		t.Fatal(err)
	}
	stats := extract[model.Resources](t, f.request(f.client, true, http.MethodGet, path+"/stats", nil, "", http.StatusOK))
	if stats.CPUPercent != nil {
		t.Errorf("served legacy invalid CPU sample %v", *stats.CPUPercent)
	}
	checkSummary()
}

func TestValidateAppAcceptsEscapedPackageDocuments(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(f.config.CatalogDir, "whoami")
	comment := "\n# " + strings.Repeat("<", 3*apppackage.MaxPackageFileBytes/4) + "\n"
	readSource := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data) + comment
	}
	body := map[string]string{"appYaml": readSource("app.yaml"), "composeYaml": readSource("compose.yaml")}
	if _, err := apppackage.Parse([]byte(body["appYaml"]), []byte(body["composeYaml"])); err != nil {
		t.Fatalf("test package is invalid: %v", err)
	}
	response := extract[struct {
		Valid    bool
		Manifest apppackage.Manifest
	}](t, f.request(f.client, true, http.MethodPost, "/apps/validate", body, "", http.StatusOK))
	if !response.Valid || response.Manifest.Metadata.ID != "whoami" {
		t.Fatalf("unexpected validation response: %+v", response)
	}

	body["appYaml"] += "\n# " + strings.Repeat("a", apppackage.MaxPackageFileBytes/2)
	problem := extract[apiError](t, f.request(f.client, true, http.MethodPost, "/apps/validate", body, "", http.StatusUnprocessableEntity))
	if problem.Code != "INVALID_PACKAGE" {
		t.Fatalf("unexpected problem for oversized YAML document: %q", problem.Code)
	}
}

func TestWebShellIsRevalidatedAfterUpgrade(t *testing.T) {
	f := newFixture(t)
	web := t.TempDir()
	if err := os.MkdirAll(filepath.Join(web, "assets"), 0755); err != nil {
		t.Fatal(err)
	}
	shell := filepath.Join(web, "index.html")
	writeShell := func(bundle string, modified time.Time) {
		t.Helper()
		if err := os.WriteFile(shell, []byte(`<script type="module" src="/assets/`+bundle+`"></script>`), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(shell, modified, modified); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(web, "assets", "index-new.js"), []byte("void 0"), 0644); err != nil {
		t.Fatal(err)
	}
	// An old file lets browsers assume days of heuristic freshness without explicit caching rules.
	built := time.Now().Add(-30 * 24 * time.Hour).Truncate(time.Second)
	writeShell("index-new.js", built)
	f.stop()
	f.config.WebDir = web
	f.start()

	get := func(path string, validators http.Header) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, f.http.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		maps.Copy(req.Header, validators)
		res, err := f.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res, string(body)
	}
	paths := []string{"/", "/instances/whoami"}
	cached := make(map[string]http.Header)
	for _, path := range paths {
		res, _ := get(path, nil)
		if res.StatusCode != http.StatusOK || res.Header.Get("Cache-Control") != "no-cache" || res.Header.Get("ETag") == "" ||
			res.Header.Get("Last-Modified") != "" {
			t.Fatalf("GET %s = %d with Cache-Control %q, ETag %q and Last-Modified %q, want 200 with no-cache and only a content validator",
				path, res.StatusCode, res.Header.Get("Cache-Control"), res.Header.Get("ETag"), res.Header.Get("Last-Modified"))
		}
		cached[path] = http.Header{"If-None-Match": {res.Header.Get("ETag")}}
		if revalidated, _ := get(path, cached[path]); revalidated.StatusCode != http.StatusNotModified {
			t.Fatalf("conditional GET %s = %d, want 304", path, revalidated.StatusCode)
		}
		// A shell cached from an earlier Server has only a modification time.
		if res, _ := get(path, http.Header{"If-Modified-Since": {time.Now().UTC().Format(http.TimeFormat)}}); res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s validated by modification time = %d, want 200", path, res.StatusCode)
		}
	}
	if res, _ := get("/assets/index-new.js", nil); res.StatusCode != http.StatusOK {
		t.Fatalf("GET asset = %d, want 200", res.StatusCode)
	}

	// Moving to an older build serves a different shell with an older modification time.
	writeShell("index-old.js", built.Add(-24*time.Hour))
	for _, path := range paths {
		if res, body := get(path, cached[path]); res.StatusCode != http.StatusOK || !strings.Contains(body, "index-old.js") {
			t.Fatalf("conditional GET %s after the shell changed = %d, %q; want 200 with the new shell", path, res.StatusCode, body)
		}
	}
}

func TestHostScopedQueueSurvivesServerRestart(t *testing.T) {
	f := newFixture(t)
	_, certA := f.enroll("Host A")
	hostB, certB := f.enroll("Host B")
	a, b := f.tlsClient(certA), f.tlsClient(certB)
	f.request(a, false, "GET", "/instances", nil, "", 401)
	f.request(f.client, true, "GET", "/agent/operations/next", nil, "", 401)
	secret := "first-secret-unique-value"
	input := installRequest{AppID: "whoami", Version: "1.0.0", InstanceID: "test-app", HostID: hostB, Config: map[string]any{"API_TOKEN": secret}}
	submit := func(status int) string {
		return extract[map[string]string](t, f.request(f.client, true, "POST", "/instances", input, "submission", status))["operationId"]
	}
	opID := submit(202)
	if opID == "" || submit(202) != opID {
		t.Fatal("install retry changed the operation")
	}
	input.Config["HOST_PORT"] = 8047
	f.request(f.client, true, "POST", "/instances", input, "submission", 409)
	f.request(a, false, "GET", "/agent/operations/next", nil, "", 204)
	f.request(f.client, true, "POST", "/instances/test-app/actions", map[string]string{"action": "stop"}, "", 409)
	f.request(a, false, "POST", "/agent/operations/"+opID+"/complete", model.TaskResult{Generation: 1, Success: true}, "", 404)
	task := extract[model.Task](t, f.request(b, false, "GET", "/agent/operations/next", nil, "", 200))
	if task.OperationID != opID || task.Deployment.HostID != hostB || task.Secrets["API_TOKEN"] != secret {
		t.Fatal("assigned task did not carry the expected target and secret")
	}

	f.stop()
	f.start()
	b = f.tlsClient(certB)
	task2 := extract[model.Task](t, f.request(b, false, "GET", "/agent/operations/next", nil, "", 200))
	if task2.OperationID != task.OperationID || task2.Deployment != task.Deployment {
		t.Fatal("restart changed claim identity")
	}
	base := "/agent/operations/" + opID
	f.request(b, false, "POST", base+"/events", model.OperationEvent{Generation: 1, Phase: "applying", Message: secret}, "", 204)
	report := &model.InstanceReport{Generation: 1, DeploymentID: task.Deployment.ID, State: "running", Health: "healthy", Logs: []model.LogLine{{Service: "web", Line: "value " + secret}}}
	result := model.TaskResult{Generation: 1, Success: true, Report: report}
	f.request(b, false, "POST", base+"/complete", result, "", 204)
	f.request(b, false, "POST", base+"/complete", result, "", 204)
	f.request(b, false, "GET", "/agent/operations/next", nil, "", 204)

	for _, path := range []string{"/instances/test-app", "/instances/test-app/logs", "/operations/" + opID, "/operations/" + opID + "/events"} {
		if raw := f.request(f.client, true, "GET", path, nil, "", 200); bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("secret in %s", path)
		}
	}
	var releaseData, secretData []byte
	if err := f.server.store.db.QueryRow("SELECT body FROM releases").Scan(&releaseData); err != nil {
		t.Fatal(err)
	}
	if err := f.server.store.db.QueryRow("SELECT value FROM secrets").Scan(&secretData); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(releaseData, []byte(secret)) || bytes.Contains(secretData, []byte(secret)) {
		t.Fatal("secret stored as plaintext")
	}
}

func TestConfigRevisionCommitsOnlySuccessfulRelease(t *testing.T) {
	f := newFixture(t)
	host, cert := f.enroll("Host")
	b := f.tlsClient(cert)
	in := installRequest{AppID: "whoami", InstanceID: "test-app", HostID: host, Config: map[string]any{"API_TOKEN": "initial-test-secret"}}
	f.request(f.client, true, "POST", "/instances", in, "", 202)

	finish := func(generation int64, success bool) model.Task {
		task := extract[model.Task](t, f.request(b, false, "GET", "/agent/operations/next", nil, "", 200))
		if task.Deployment.Generation != generation {
			t.Fatalf("generation = %d", task.Deployment.Generation)
		}
		f.request(b, false, "POST", "/agent/operations/"+task.OperationID+"/complete", model.TaskResult{Generation: generation - 1}, "", 409)
		f.request(b, false, "POST", "/agent/operations/"+task.OperationID+"/complete", model.TaskResult{Generation: generation, Success: success, ErrorCode: "COMPOSE_FAILED", Error: "initial-test-secret"}, "", 204)
		return task
	}
	original := finish(1, true)

	change := func(revision int, status int) {
		f.request(f.client, true, "PATCH", "/instances/test-app/config", map[string]any{
			"expectedRevision": revision, "config": map[string]any{"HOSTNAME": "changed.home.arpa"},
		}, "", status)
	}
	instance := func() model.Instance {
		return extract[model.Instance](t, f.request(f.client, true, "GET", "/instances/test-app", nil, "", 200))
	}
	change(2, 409)
	change(1, 202)
	failed := finish(2, false)
	if raw := f.request(f.client, true, "GET", "/operations/"+failed.OperationID, nil, "", 200); strings.Contains(string(raw), "initial-test-secret") {
		t.Fatal("raw task error returned")
	}
	if i := instance(); i.Revision != 1 || i.CurrentReleaseID != original.ReleaseID {
		t.Fatal("failed candidate replaced effective configuration")
	}
	change(1, 202)
	applied := finish(3, true)
	if i := instance(); i.Revision != 2 || i.CurrentReleaseID != applied.ReleaseID || i.Config["HOSTNAME"] != "changed.home.arpa" {
		t.Fatalf("successful config did not commit: %+v", i)
	}
	change(1, 409)
}

func TestPendingOperationPrecedesMutationStateConflicts(t *testing.T) {
	f := newFixture(t)
	hostID, cert := f.enroll("Host")
	agent := f.tlsClient(cert)
	input := installRequest{AppID: "whoami", InstanceID: "test-app", HostID: hostID, Config: map[string]any{"API_TOKEN": "test-value"}}
	f.request(f.client, true, http.MethodPost, "/instances", input, "", http.StatusAccepted)
	const instance = "/instances/test-app"
	check := func(method, path string, body any, want string) {
		t.Helper()
		problem := extract[apiError](t, f.request(f.client, true, method, path, body, "", http.StatusConflict))
		if problem.Code != want {
			t.Errorf("%s %s: got %s, want %s", method, path, problem.Code, want)
		}
	}
	finish := func(success bool) {
		t.Helper()
		task := extract[model.Task](t, f.request(agent, false, http.MethodGet, "/agent/operations/next", nil, "", http.StatusOK))
		result := model.TaskResult{Generation: task.Deployment.Generation, Success: success}
		f.request(agent, false, http.MethodPost, "/agent/operations/"+task.OperationID+"/complete", result, "", http.StatusNoContent)
	}

	patch := map[string]any{"expectedRevision": 2, "config": map[string]any{"HOSTNAME": "new-name"}}
	check(http.MethodPatch, instance+"/config", patch, "OPERATION_IN_PROGRESS")
	finish(true)
	check(http.MethodPatch, instance+"/config", patch, "REVISION_CONFLICT")

	start := map[string]string{"action": "start"}
	f.request(f.client, true, http.MethodDelete, instance, nil, "", http.StatusAccepted)
	check(http.MethodPost, instance+"/actions", start, "OPERATION_IN_PROGRESS")
	finish(false)
	check(http.MethodPost, instance+"/actions", start, "INSTANCE_UNINSTALLED")
	f.request(f.client, true, http.MethodDelete, instance, nil, "", http.StatusAccepted)
	finish(true)
	check(http.MethodPost, instance+"/actions", start, "INSTANCE_UNINSTALLED")
}

func TestHostPortsStayReservedUntilUninstall(t *testing.T) {
	f := newFixture(t)
	hostA, cert := f.enroll("Host A")
	hostB, _ := f.enroll("Host B")
	agent := f.tlsClient(cert)
	install := func(id, host string, port, status int) []byte {
		t.Helper()
		in := installRequest{AppID: "whoami", InstanceID: id, HostID: host, Config: map[string]any{"API_TOKEN": "test-value", "HOST_PORT": port}}
		if id == "second" {
			in.Config["BIND_ADDRESS"] = "0.0.0.0"
		}
		return f.request(f.client, true, http.MethodPost, "/instances", in, "", status)
	}
	configure := func(id string, revision int64, port, status int) []byte {
		t.Helper()
		body := map[string]any{"expectedRevision": revision, "config": map[string]any{"HOST_PORT": port}}
		return f.request(f.client, true, http.MethodPatch, "/instances/"+id+"/config", body, "", status)
	}
	conflict := func(raw []byte, holder string) {
		t.Helper()
		problem := extract[apiError](t, raw)
		if problem.Code != "PORT_CONFLICT" || !strings.Contains(problem.Detail, holder) {
			t.Fatalf("got %s %q, want PORT_CONFLICT held by %s", problem.Code, problem.Detail, holder)
		}
	}
	finish := func(success bool) {
		t.Helper()
		task := extract[model.Task](t, f.request(agent, false, http.MethodGet, "/agent/operations/next", nil, "", http.StatusOK))
		result := model.TaskResult{Generation: task.Deployment.Generation, Success: success}
		f.request(agent, false, http.MethodPost, "/agent/operations/"+task.OperationID+"/complete", result, "", http.StatusNoContent)
	}

	install("first", hostA, 18081, http.StatusAccepted)
	conflict(install("second", hostA, 18081, http.StatusConflict), "first")
	install("elsewhere", hostB, 18081, http.StatusAccepted)
	finish(true)
	first := extract[model.Instance](t, f.request(f.client, true, http.MethodGet, "/instances/first", nil, "", http.StatusOK))
	want := model.PublishedPort{Service: "web", Port: apppackage.Port{Host: "127.0.0.1", Published: 18081, Target: 80, Protocol: "tcp"}}
	if len(first.Ports) != 1 || first.Ports[0] != want {
		t.Fatalf("ports = %+v", first.Ports)
	}

	f.request(f.client, true, http.MethodPost, "/instances/first/actions", map[string]string{"action": "stop"}, "", http.StatusAccepted)
	finish(true)
	conflict(install("second", hostA, 18081, http.StatusConflict), "first")
	f.request(f.client, true, http.MethodGet, "/instances/second", nil, "", http.StatusNotFound)
	install("second", hostA, 18082, http.StatusAccepted)
	finish(true)
	conflict(configure("second", 1, 18081, http.StatusConflict), "first")
	operations := extract[[]model.Operation](t, f.request(f.client, true, http.MethodGet, "/operations?instanceId=second", nil, "", http.StatusOK))
	if len(operations) != 1 || operations[0].Type != "install" {
		t.Fatalf("conflicting requests must not enqueue operations: %+v", operations)
	}

	// Until the change finishes, either release may hold the ports.
	configure("first", 1, 18083, http.StatusAccepted)
	conflict(install("third", hostA, 18081, http.StatusConflict), "first")
	conflict(install("third", hostA, 18083, http.StatusConflict), "first")
	finish(false)
	install("third", hostA, 18083, http.StatusAccepted)
	finish(true)

	install("failed-install", hostA, 18084, http.StatusAccepted)
	finish(false)
	conflict(install("retry", hostA, 18084, http.StatusConflict), "failed-install")
	f.request(f.client, true, http.MethodDelete, "/instances/failed-install", nil, "", http.StatusAccepted)
	finish(false)
	conflict(install("retry", hostA, 18084, http.StatusConflict), "failed-install")
	f.request(f.client, true, http.MethodDelete, "/instances/failed-install", nil, "", http.StatusAccepted)
	finish(true)
	install("retry", hostA, 18084, http.StatusAccepted)
	finish(true)

	f.request(f.client, true, http.MethodDelete, "/instances/first", nil, "", http.StatusAccepted)
	conflict(install("fourth", hostA, 18081, http.StatusConflict), "first")
	finish(true)
	install("fourth", hostA, 18081, http.StatusAccepted)
}

func TestHostPortViewsReadCurrentAndPendingReleases(t *testing.T) {
	f := newFixture(t)
	host, cert := f.enroll("Host")
	agent := f.tlsClient(cert)
	in := installRequest{AppID: "whoami", InstanceID: "ports", HostID: host, Config: map[string]any{"API_TOKEN": "test-value", "HOST_PORT": 18081}}
	f.request(f.client, true, http.MethodPost, "/instances", in, "", http.StatusAccepted)
	claim := func() model.Task {
		t.Helper()
		return extract[model.Task](t, f.request(agent, false, http.MethodGet, "/agent/operations/next", nil, "", http.StatusOK))
	}
	complete := func(task model.Task, success bool) {
		t.Helper()
		result := model.TaskResult{Generation: task.Deployment.Generation, Success: success}
		f.request(agent, false, http.MethodPost, "/agent/operations/"+task.OperationID+"/complete", result, "", http.StatusNoContent)
	}
	complete(claim(), true)

	// The instance body from before the port inventory has only the probe's port.
	if _, err := f.server.store.db.Exec(`UPDATE instances SET body=CAST(json_set(
		json_remove(CAST(body AS TEXT),'$.ports'),'$.endpointPort',18081) AS BLOB) WHERE id=?`, in.InstanceID); err != nil {
		t.Fatal(err)
	}
	check := func(current, pending int, wantStatus string) {
		t.Helper()
		detail := extract[model.Instance](t, f.request(f.client, true, http.MethodGet, "/instances/ports", nil, "", http.StatusOK))
		hostViews := extract[[]model.Instance](t, f.request(f.client, true, http.MethodGet, "/hosts/"+host+"/instances", nil, "", http.StatusOK))
		all := extract[[]model.Instance](t, f.request(f.client, true, http.MethodGet, "/instances", nil, "", http.StatusOK))
		for endpoint, views := range map[string][]model.Instance{"instance": {detail}, "host": hostViews, "list": all} {
			if len(views) != 1 || views[0].OperationStatus != wantStatus {
				t.Fatalf("%s: got %+v, want one %s instance", endpoint, views, wantStatus)
			}
			view := views[0]
			if len(view.Ports) != 1 || view.Ports[0].Published != current {
				t.Fatalf("%s: got current ports %+v, want %d", endpoint, view.Ports, current)
			}
			if pending == 0 && len(view.PendingPorts) != 0 || pending != 0 && (len(view.PendingPorts) != 1 || view.PendingPorts[0].Published != pending) {
				t.Fatalf("%s: got pending ports %+v, want %d", endpoint, view.PendingPorts, pending)
			}
		}
	}
	check(18081, 0, "succeeded")

	patch := map[string]any{"expectedRevision": 1, "config": map[string]any{"HOST_PORT": 18082}}
	f.request(f.client, true, http.MethodPatch, "/instances/ports/config", patch, "", http.StatusAccepted)
	check(18081, 18082, "queued")
	task := claim()
	check(18081, 18082, "running")
	complete(task, false)
	check(18081, 0, "failed")
	f.request(f.client, true, http.MethodPatch, "/instances/ports/config", patch, "", http.StatusAccepted)
	complete(claim(), true)
	check(18082, 0, "succeeded")
	shifted := in
	shifted.InstanceID = "previous-port"
	f.request(f.client, true, http.MethodPost, "/instances", shifted, "", http.StatusAccepted)
}

func TestHostPortReservationsDistinguishTCPAndUDP(t *testing.T) {
	f := newFixture(t)
	app := []byte(`apiVersion: homelab.dev/v1
kind: App
metadata:
  id: udp-listener
  name: UDP listener
  version: 1.0.0
spec:
  runtime:
    type: docker-compose
    file: compose.yaml
`)
	compose := []byte(`services:
  listener:
    image: alpine:3.23.0
    ports: ['0.0.0.0:18081:53/udp']
`)
	p, err := apppackage.Parse(app, compose)
	if err != nil {
		t.Fatal(err)
	}
	f.server.apps = append(f.server.apps, p)
	host, _ := f.enroll("Host")
	tcp := installRequest{AppID: "whoami", InstanceID: "tcp", HostID: host, Config: map[string]any{"API_TOKEN": "test-value", "HOST_PORT": 18081}}
	f.request(f.client, true, http.MethodPost, "/instances", tcp, "", http.StatusAccepted)
	udp := installRequest{AppID: "udp-listener", InstanceID: "udp", HostID: host}
	f.request(f.client, true, http.MethodPost, "/instances", udp, "", http.StatusAccepted)

	udp.InstanceID = "udp-conflict"
	raw := f.request(f.client, true, http.MethodPost, "/instances", udp, "", http.StatusConflict)
	problem := extract[apiError](t, raw)
	if problem.Code != "PORT_CONFLICT" || !strings.Contains(problem.Detail, "18081/udp") {
		t.Fatalf("expected UDP port conflict: %+v", problem)
	}
}

func TestAgentDispatchWaitsForRuntimeRecovery(t *testing.T) {
	f := newFixture(t)
	hostID, cert := f.enroll("Host")
	agent := f.tlsClient(cert)
	heartbeat := func(status string) {
		f.request(agent, false, http.MethodPost, "/agent/heartbeat", model.Heartbeat{RuntimeStatus: status}, "", 204)
	}
	heartbeat("not_ready")
	input := installRequest{AppID: "whoami", InstanceID: "test-app", HostID: hostID, Config: map[string]any{"API_TOKEN": "test-value"}}
	op := extract[map[string]string](t, f.request(f.client, true, http.MethodPost, "/instances", input, "", 202))["operationId"]
	next := "/agent/operations/next?wait=10ms"
	f.request(agent, false, http.MethodGet, next, nil, "", 204)
	stored := extract[model.Operation](t, f.request(f.client, true, http.MethodGet, "/operations/"+op, nil, "", 200))
	if stored.Status != "queued" || stored.StartedAt != nil {
		t.Fatalf("unavailable runtime changed operation: %+v", stored)
	}
	heartbeat("ready")
	task := extract[model.Task](t, f.request(agent, false, http.MethodGet, next, nil, "", 200))
	if task.OperationID != op || task.Deployment.HostID != hostID {
		t.Fatalf("runtime recovery changed task identity: %+v", task.Deployment)
	}
}

func TestHeadDoesNotClaimOperation(t *testing.T) {
	f := newFixture(t)
	hostID, cert := f.enroll("Host")
	agent := f.tlsClient(cert)
	input := installRequest{AppID: "whoami", InstanceID: "test-app", HostID: hostID, Config: map[string]any{"API_TOKEN": "test-value"}}
	op := extract[map[string]string](t, f.request(f.client, true, http.MethodPost, "/instances", input, "", 202))["operationId"]
	f.request(agent, false, http.MethodHead, "/agent/operations/next", nil, "", 405)
	stored := extract[model.Operation](t, f.request(f.client, true, http.MethodGet, "/operations/"+op, nil, "", 200))
	if stored.Status != "queued" || stored.StartedAt != nil {
		t.Fatalf("HEAD changed operation: %+v", stored)
	}
	task := extract[model.Task](t, f.request(agent, false, http.MethodGet, "/agent/operations/next", nil, "", 200))
	if task.OperationID != op {
		t.Fatalf("unexpected operation %q", task.OperationID)
	}
}

func TestCompletionRequiresSuccess(t *testing.T) {
	f := newFixture(t)
	hostID, cert := f.enroll("Host")
	agent := f.tlsClient(cert)
	input := installRequest{AppID: "whoami", InstanceID: "test-app", HostID: hostID, Config: map[string]any{"API_TOKEN": "test-value"}}
	f.request(f.client, true, http.MethodPost, "/instances", input, "", http.StatusAccepted)
	task := extract[model.Task](t, f.request(agent, false, http.MethodGet, "/agent/operations/next", nil, "", http.StatusOK))
	opPath := "/operations/" + task.OperationID
	completePath := "/agent" + opPath + "/complete"

	for _, body := range []map[string]any{
		{"deploymentGeneration": task.Deployment.Generation},
		{"deploymentGeneration": task.Deployment.Generation, "success": nil},
	} {
		problem := extract[apiError](t, f.request(agent, false, http.MethodPost, completePath, body, "", http.StatusUnprocessableEntity))
		if problem.Code != "INVALID_TASK_RESULT" {
			t.Fatalf("unexpected problem code %q", problem.Code)
		}
		op := extract[model.Operation](t, f.request(f.client, true, http.MethodGet, opPath, nil, "", http.StatusOK))
		if op.Status != "running" || op.FinishedAt != nil {
			t.Fatalf("malformed completion changed operation: %+v", op)
		}
	}

	failed := model.TaskResult{Generation: task.Deployment.Generation, Success: false, ErrorCode: "COMPOSE_FAILED"}
	f.request(agent, false, http.MethodPost, completePath, failed, "", http.StatusNoContent)
	op := extract[model.Operation](t, f.request(f.client, true, http.MethodGet, opPath, nil, "", http.StatusOK))
	if op.Status != "failed" || op.FinishedAt == nil || op.ErrorCode != failed.ErrorCode {
		t.Fatalf("explicit failure did not finish operation: %+v", op)
	}
}

func TestManagedStartupRequiresAgentSupportAndReportsJobFailure(t *testing.T) {
	f := newFixture(t)
	legacyDir := filepath.Join(f.config.CatalogDir, "whoami")
	manifest, err := os.ReadFile(filepath.Join(legacyDir, "app.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(filepath.Join(legacyDir, "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	source = append(source, []byte(`
    depends_on:
      setup--db:
        condition: service_completed_successfully
  setup--db:
    image: alpine:3.22.0
    x-duckyard-init: true
    environment:
      TEST_SECRET: ${API_TOKEN}
`)...)
	managedDir := filepath.Join(f.config.CatalogDir, "managed-whoami")
	if err := os.Mkdir(managedDir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{
		"app.yaml":     bytes.Replace(manifest, []byte("  id: whoami\n"), []byte("  id: managed-whoami\n"), 1),
		"compose.yaml": source,
	} {
		if err := os.WriteFile(filepath.Join(managedDir, name), content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	f.stop()
	f.start()

	hostID, cert := f.enroll("Host")
	agent := f.tlsClient(cert)
	heartbeat := model.Heartbeat{RuntimeStatus: "ready"}
	next := func() model.Task {
		return extract[model.Task](t, f.request(agent, false, "GET", "/agent/operations/next", nil, "", 200))
	}
	succeed := func(task model.Task) {
		f.request(agent, false, "POST", "/agent/operations/"+task.OperationID+"/complete",
			model.TaskResult{Generation: task.Deployment.Generation, Success: true}, "", 204)
	}
	f.request(agent, false, "POST", "/agent/heartbeat", heartbeat, "", 204)
	const secret = "multiservice-test-secret"
	input := installRequest{AppID: "managed-whoami", InstanceID: "managed-app", HostID: hostID, Config: map[string]any{"API_TOKEN": secret}}
	problem := extract[apiError](t, f.request(f.client, true, "POST", "/instances", input, "", 409))
	if problem.Code != "AGENT_UPGRADE_REQUIRED" {
		t.Fatalf("unsupported Host operation returned %s", problem.Code)
	}
	legacy := installRequest{AppID: "whoami", InstanceID: "legacy-app", HostID: hostID, Config: map[string]any{"API_TOKEN": secret, "HOST_PORT": 18081}}
	f.request(f.client, true, "POST", "/instances", legacy, "", 202)
	succeed(next())
	heartbeat.ManagedStartupSupported = true
	f.request(agent, false, "POST", "/agent/heartbeat", heartbeat, "", 204)
	managed := extract[map[string]string](t, f.request(f.client, true, "POST", "/instances", input, "", 202))["operationId"]
	heartbeat.ManagedStartupSupported = false
	f.request(agent, false, "POST", "/agent/heartbeat", heartbeat, "", 204)
	restart := extract[map[string]string](t, f.request(f.client, true, "POST", "/instances/legacy-app/actions",
		map[string]string{"action": "restart"}, "", 202))["operationId"]
	legacy.InstanceID = "later-legacy"
	legacy.Config["HOST_PORT"] = 18082
	later := extract[map[string]string](t, f.request(f.client, true, "POST", "/instances", legacy, "", 202))["operationId"]
	f.stop()
	f.start()
	agent = f.tlsClient(cert)
	if task := next(); task.OperationID != restart || task.Type != "restart" {
		t.Fatalf("wanted the first compatible queued operation %q, got %q", restart, task.OperationID)
	}
	heartbeat.ManagedStartupSupported = true
	f.request(agent, false, "POST", "/agent/heartbeat", heartbeat, "", 204)
	running := next()
	if running.OperationID != restart {
		t.Fatalf("capability recovery bypassed the running operation %q", restart)
	}
	succeed(running)
	task := next()
	if task.OperationID != managed {
		t.Fatalf("wanted the earlier managed operation %q, got %q", managed, task.OperationID)
	}
	heartbeat.ManagedStartupSupported = false
	f.request(agent, false, "POST", "/agent/heartbeat", heartbeat, "", 204)
	f.request(agent, false, "GET", "/agent/operations/next", nil, "", 204)
	heartbeat.ManagedStartupSupported = true
	f.request(agent, false, "POST", "/agent/heartbeat", heartbeat, "", 204)
	if resumed := next(); resumed.OperationID != managed {
		t.Fatalf("wanted the running managed operation %q, got %q", managed, resumed.OperationID)
	}
	exitCode := 17
	result := model.TaskResult{
		Generation: task.Deployment.Generation,
		ErrorCode:  "COMPOSE_FAILED",
		Failure: &model.OperationFailure{Service: "setup--db", Phase: "applying", Reason: "exit_nonzero", ExitCode: &exitCode,
			Diagnostic: "initialization rejected " + secret},
		Report: &model.InstanceReport{
			DeploymentID: task.Deployment.ID, Generation: task.Deployment.Generation, State: "degraded", Health: "unhealthy",
			Services: []model.ServiceReport{
				{Service: "setup--db", Init: true, State: "failed", ExitCode: &exitCode},
				{Service: "web", State: "pending"},
			},
		},
	}
	opPath := "/operations/" + task.OperationID
	f.request(agent, false, "POST", "/agent"+opPath+"/complete", result, "", 204)
	op := extract[model.Operation](t, f.request(f.client, true, "GET", opPath, nil, "", 200))
	if op.Status != "failed" || op.Failure == nil || op.Failure.Service != "setup--db" ||
		op.Failure.Reason != "exit_nonzero" || op.Failure.Diagnostic != "initialization rejected [redacted]" ||
		op.Failure.ExitCode == nil || *op.Failure.ExitCode != 17 {
		t.Fatalf("operation did not retain the redacted job failure: %+v", op.Failure)
	}
	events := extract[[]model.OperationEvent](t, f.request(f.client, true, "GET", opPath+"/events", nil, "", 200))
	if last := events[len(events)-1]; last.Phase != "failed" || last.Failure == nil || last.Failure.Diagnostic != op.Failure.Diagnostic {
		t.Fatalf("failure event did not match the operation: %+v", last)
	}
	instance := extract[model.Instance](t, f.request(f.client, true, "GET", "/instances/"+input.InstanceID, nil, "", 200))
	if len(instance.Services) != 2 || !instance.Services[0].Init || instance.Services[0].State != "failed" || instance.Services[1].State != "pending" {
		t.Fatalf("instance did not expose the service states: %+v", instance.Services)
	}
	if task := next(); task.OperationID != later {
		t.Fatalf("wanted the remaining legacy operation %q, got %q", later, task.OperationID)
	}
}

func TestClaimSkipsOversizedLegacyOperation(t *testing.T) {
	f := newFixture(t)
	hostID, cert := f.enroll("Host")
	agent := f.tlsClient(cert)
	// This fixture deliberately reads full-sized SQLite records with race instrumentation.
	agent.Timeout = 20 * time.Second
	f.client.Timeout = 20 * time.Second
	submit := func(id string, port int) string {
		input := installRequest{AppID: "whoami", InstanceID: id, HostID: hostID, Config: map[string]any{"API_TOKEN": "test-value", "HOST_PORT": port}}
		return extract[map[string]string](t, f.request(f.client, true, http.MethodPost, "/instances", input, "", 202))["operationId"]
	}
	legacy := submit("old-app", 18081)
	next := submit("next-app", 18082)
	db := f.server.store.db
	rel, err := scanJSON[release](db.QueryRow(`SELECT r.body FROM releases r
		JOIN operations o ON r.id=o.release_id WHERE o.id=?`, legacy))
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a previously stored plan that this Agent cannot receive.
	service := rel.Plan.Compose.Services["web"]
	service.Command = []string{strings.Repeat(" ", model.MaxTaskBodyBytes)}
	rel.Plan.Compose.Services["web"] = service
	if _, err := db.Exec("UPDATE releases SET body=? WHERE id=?", encode(rel), rel.ID); err != nil {
		t.Fatal(err)
	}

	task := extract[model.Task](t, f.request(agent, false, http.MethodGet, "/agent/operations/next", nil, "", 200))
	if task.OperationID != next {
		t.Fatalf("received operation %q, want %q", task.OperationID, next)
	}
	failed := extract[model.Operation](t, f.request(f.client, true, http.MethodGet, "/operations/"+legacy, nil, "", 200))
	if failed.Status != "failed" || failed.ErrorCode != "DEPLOYMENT_TOO_LARGE" || failed.FinishedAt == nil {
		t.Fatalf("unexpected legacy operation state: %+v", failed)
	}
	f.request(agent, false, http.MethodPost, "/agent/operations/"+next+"/complete", model.TaskResult{Generation: 1, Success: true}, "", 204)
	accepted := extract[map[string]string](t, f.request(f.client, true, http.MethodDelete, "/instances/old-app", nil, "", 202))
	cleanup := extract[model.Task](t, f.request(agent, false, http.MethodGet, "/agent/operations/next", nil, "", 200))
	if cleanup.Type != "uninstall" || cleanup.OperationID != accepted["operationId"] || len(cleanup.Secrets) != 0 {
		t.Fatal("legacy cleanup was not issued without credentials")
	}
	if len(cleanup.Plan.Compose.Services["web"].Command) != 0 || len(cleanup.Plan.Storage) != 0 {
		t.Fatal("cleanup included runtime material")
	}
	f.request(agent, false, http.MethodPost, "/agent/operations/"+cleanup.OperationID+"/complete", model.TaskResult{Generation: 2, Success: true}, "", 204)
	i := extract[model.Instance](t, f.request(f.client, true, http.MethodGet, "/instances/old-app", nil, "", 200))
	if i.ObservedState != "uninstalled" {
		t.Fatalf("legacy instance did not retire: %+v", i)
	}
}

func TestCompleteAcceptsServiceReportFromCompactPackage(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(f.config.CatalogDir, "many-services")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const manifest = `apiVersion: homelab.dev/v1
kind: App
metadata: {id: many-services, name: Many Services, version: 1.0.0}
spec: {runtime: {type: docker-compose, file: compose.yaml}}
`
	services := make(map[string]map[string]string, 39000)
	image := map[string]string{"image": "a:0.0.0"}
	for i := range 39000 {
		services[strconv.FormatInt(int64(i), 36)] = image
	}
	compose := encode(map[string]any{"services": services})
	if len(compose) > apppackage.MaxPackageFileBytes {
		t.Fatalf("fixture exceeds the source limit: %d bytes", len(compose))
	}
	for name, content := range map[string][]byte{"app.yaml": []byte(manifest), "compose.yaml": compose} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	f.stop()
	f.start()
	hostID, cert := f.enroll("Host")
	agent := f.tlsClient(cert)
	agent.Timeout = 20 * time.Second
	f.client.Timeout = 20 * time.Second
	input := installRequest{AppID: "many-services", InstanceID: "many-services", HostID: hostID}
	f.request(f.client, true, http.MethodPost, "/instances", input, "", 202)
	task := extract[model.Task](t, f.request(agent, false, http.MethodGet, "/agent/operations/next", nil, "", 200))
	report := model.InstanceReport{
		DeploymentID: task.Deployment.ID, Generation: task.Deployment.Generation, State: "stopped", Health: "unknown",
	}
	for _, name := range task.Plan.ServiceNames() {
		report.Services = append(report.Services, model.ServiceReport{Service: name, State: "pending", Health: "unknown"})
	}
	result := model.TaskResult{Generation: task.Deployment.Generation, ErrorCode: "IMAGE_PULL_FAILED", Report: &report}
	if size := len(encode(result)); size <= 2<<20 || size > model.MaxHeartbeatBodyBytes {
		t.Fatalf("fixture must fit the report limit but exceed the former completion limit: %d bytes", size)
	} else {
		t.Logf("accepted package source %d bytes, operation result %d bytes", len(compose), size)
	}
	path := "/operations/" + task.OperationID
	f.request(agent, false, http.MethodPost, "/agent"+path+"/complete", result, "", 204)
	op := extract[model.Operation](t, f.request(f.client, true, http.MethodGet, path, nil, "", 200))
	if op.Status != "failed" || op.ErrorCode != result.ErrorCode || op.FinishedAt == nil {
		t.Fatalf("large service report did not finish its operation: %+v", op)
	}
	instance := extract[model.Instance](t, f.request(f.client, true, http.MethodGet, "/instances/many-services", nil, "", 200))
	if len(instance.Services) != len(services) {
		t.Fatalf("saved %d of %d service states", len(instance.Services), len(services))
	}
	next := extract[map[string]string](t, f.request(f.client, true, http.MethodPost, "/instances/many-services/actions",
		map[string]string{"action": "start"}, "", 202))["operationId"]
	claimed := extract[model.Task](t, f.request(agent, false, http.MethodGet, "/agent/operations/next", nil, "", 200))
	if claimed.OperationID != next {
		t.Fatalf("wanted next operation %q, got %q", next, claimed.OperationID)
	}
}

func TestStateOnlyCompletionKeepsTelemetry(t *testing.T) {
	f := newFixture(t)
	hostID, cert := f.enroll("Host")
	agent := f.tlsClient(cert)
	input := installRequest{AppID: "whoami", InstanceID: "test-app", HostID: hostID, Config: map[string]any{"API_TOKEN": "test-value"}}
	f.request(f.client, true, http.MethodPost, "/instances", input, "", 202)
	next := func() model.Task {
		return extract[model.Task](t, f.request(agent, false, http.MethodGet, "/agent/operations/next", nil, "", 200))
	}
	finish := func(task model.Task, report model.InstanceReport, success bool) {
		result := model.TaskResult{Generation: task.Deployment.Generation, Success: success, Report: &report}
		f.request(agent, false, http.MethodPost, "/agent/operations/"+task.OperationID+"/complete", result, "", 204)
	}
	task := next()
	used, cpu := uint64(15), float64(0)
	sample := model.InstanceReport{
		DeploymentID: task.Deployment.ID, Generation: task.Deployment.Generation, State: "running", Health: "healthy",
		Logs: []model.LogLine{{Service: "web", Line: "ready"}}, Resources: model.Resources{CPUPercent: &cpu, MemoryUsed: &used},
	}
	finish(task, sample, true)
	f.request(f.client, true, http.MethodPost, "/instances/test-app/actions", map[string]string{"action": "restart"}, "", 202)
	task = next()
	state := model.InstanceReport{DeploymentID: task.Deployment.ID, Generation: task.Deployment.Generation, State: "running", Health: "healthy"}
	finish(task, state, false)
	logs := extract[[]model.LogLine](t, f.request(f.client, true, http.MethodGet, "/instances/test-app/logs", nil, "", 200))
	stats := extract[model.Resources](t, f.request(f.client, true, http.MethodGet, "/instances/test-app/stats", nil, "", 200))
	if len(logs) != 1 || logs[0].Line != sample.Logs[0].Line || stats.CPUPercent == nil || *stats.CPUPercent != 0 || stats.MemoryUsed == nil || *stats.MemoryUsed != used {
		t.Fatalf("last telemetry loss: logs=%+v stats=%+v", logs, stats)
	}
	for _, path := range []string{"/instances", "/hosts/" + hostID + "/instances"} {
		instances := extract[[]model.Instance](t, f.request(f.client, true, http.MethodGet, path, nil, "", 200))
		if len(instances) != 1 || instances[0].OperationStatus != "failed" || instances[0].Health != "healthy" {
			t.Fatalf("%s: missing distinct state of latest operation: %+v", path, instances)
		}
	}
	hb := model.Heartbeat{RuntimeStatus: "ready", Instances: []model.InstanceReport{state}}
	hb.Instances[0].Logs = []model.LogLine{}
	nextUsed := uint64(20)
	hb.Instances[0].Resources = model.Resources{MemoryUsed: &nextUsed, MemoryTotal: 100}
	f.request(agent, false, http.MethodPost, "/agent/heartbeat", hb, "", 204)
	if logs := extract[[]model.LogLine](t, f.request(f.client, true, http.MethodGet, "/instances/test-app/logs", nil, "", 200)); len(logs) != 0 {
		t.Fatalf("explicit empty logs did not replace snapshot: %+v", logs)
	}
	stats = extract[model.Resources](t, f.request(f.client, true, http.MethodGet, "/instances/test-app/stats", nil, "", 200))
	if stats.CPUPercent == nil || *stats.CPUPercent != 0 || stats.MemoryUsed == nil || *stats.MemoryUsed != nextUsed {
		t.Fatalf("partial telemetry snapshot did not preserve measured CPU: %+v", stats)
	}
}

func TestHeartbeatRetainsObservationsAcrossHostAndGenerationMismatch(t *testing.T) {
	f := newFixture(t)
	hostID, cert := f.enroll("Assigned Host")
	_, otherCert := f.enroll("Other Host")
	owner, other := f.tlsClient(cert), f.tlsClient(otherCert)
	input := installRequest{AppID: "whoami", InstanceID: "test-app", HostID: hostID, Config: map[string]any{"API_TOKEN": "test-value"}}
	f.request(f.client, true, http.MethodPost, "/instances", input, "", http.StatusAccepted)
	finish := func() model.Deployment {
		t.Helper()
		task := extract[model.Task](t, f.request(owner, false, http.MethodGet, "/agent/operations/next", nil, "", http.StatusOK))
		d := task.Deployment
		result := model.TaskResult{Generation: d.Generation, Success: true}
		f.request(owner, false, http.MethodPost, "/agent/operations/"+task.OperationID+"/complete", result, "", http.StatusNoContent)
		return d
	}
	const path = "/instances/test-app"
	previous := finish()
	f.request(f.client, true, http.MethodPost, path+"/actions", map[string]string{"action": "stop"}, "", http.StatusAccepted)
	current := finish()

	heartbeat := func(client *http.Client, report model.InstanceReport) {
		t.Helper()
		body := model.Heartbeat{RuntimeStatus: "ready", Instances: []model.InstanceReport{report}}
		f.request(client, false, http.MethodPost, "/agent/heartbeat", body, "", http.StatusNoContent)
	}
	valid := model.InstanceReport{
		DeploymentID: current.ID, Generation: current.Generation, State: "stopped", Health: "unknown",
		Logs: []model.LogLine{{Service: "web", Line: "current observation"}},
	}
	assertCurrent := func(after string) {
		t.Helper()
		instance := extract[model.Instance](t, f.request(f.client, true, http.MethodGet, path, nil, "", http.StatusOK))
		logs := extract[[]model.LogLine](t, f.request(f.client, true, http.MethodGet, path+"/logs", nil, "", http.StatusOK))
		if instance.ObservedState != valid.State || instance.Health != valid.Health || len(logs) != 1 || logs[0] != valid.Logs[0] {
			t.Fatalf("%s: observed %s, health %s, logs %+v", after, instance.ObservedState, instance.Health, logs)
		}
	}
	heartbeat(owner, valid)
	assertCurrent("assigned Host's current generation")

	unrelated := model.InstanceReport{
		DeploymentID: current.ID, Generation: current.Generation, State: "running", Health: "healthy",
		Logs: []model.LogLine{{Service: "web", Line: "different observation"}},
	}
	heartbeat(other, unrelated)
	assertCurrent("other Host's report")
	unrelated.Generation = previous.Generation
	heartbeat(owner, unrelated)
	assertCurrent("assigned Host's stale report")
}

func TestCompletionPreservesLaterSameGenerationHeartbeat(t *testing.T) {
	f := newFixture(t)
	hostID, cert := f.enroll("Host")
	agent := f.tlsClient(cert)
	input := installRequest{AppID: "whoami", InstanceID: "test-app", HostID: hostID, Config: map[string]any{"API_TOKEN": "test-value"}}
	f.request(f.client, true, http.MethodPost, "/instances", input, "", 202)
	task := extract[model.Task](t, f.request(agent, false, http.MethodGet, "/agent/operations/next", nil, "", 200))
	verified := model.InstanceReport{
		DeploymentID: task.Deployment.ID,
		Generation:   task.Deployment.Generation,
		State:        "running",
		Health:       "healthy",
	}
	later := verified
	later.State, later.Health = "stopped", "unknown"
	hb := model.Heartbeat{RuntimeStatus: "ready", Instances: []model.InstanceReport{later}}
	f.request(agent, false, http.MethodPost, "/agent/heartbeat", hb, "", 204)
	result := model.TaskResult{Generation: task.Deployment.Generation, Success: true, Report: &verified}
	f.request(agent, false, http.MethodPost, "/agent/operations/"+task.OperationID+"/complete", result, "", 204)

	instance := extract[model.Instance](t, f.request(f.client, true, http.MethodGet, "/instances/test-app", nil, "", 200))
	if instance.OperationStatus != "succeeded" || instance.ObservedState != "stopped" || instance.Health != "unknown" {
		t.Fatalf("completion overrode the later observation: %+v", instance)
	}
}

func TestLogRedactionDoesNotRewriteItsReplacement(t *testing.T) {
	f := newFixture(t)
	hostID, cert := f.enroll("Host")
	agent := f.tlsClient(cert)
	input := installRequest{AppID: "whoami", InstanceID: "test-app", HostID: hostID, Config: map[string]any{"API_TOKEN": "act\r\nact\r\n[redacted] sample-tail"}}
	f.request(f.client, true, http.MethodPost, "/instances", input, "", 202)
	task := extract[model.Task](t, f.request(agent, false, http.MethodGet, "/agent/operations/next", nil, "", 200))
	report := model.InstanceReport{
		DeploymentID: task.Deployment.ID,
		Generation:   task.Deployment.Generation,
		State:        "running",
		Logs: []model.LogLine{
			{Service: "web", Line: "value: act"},
			{Service: "web", Line: "value: [redacted]"},
			{Service: "web", Line: "value: [redacted] sample-tail"},
		},
	}
	f.request(agent, false, http.MethodPost, "/agent/heartbeat", model.Heartbeat{RuntimeStatus: "ready", Instances: []model.InstanceReport{report}}, "", 204)
	logs := extract[[]model.LogLine](t, f.request(f.client, true, http.MethodGet, "/instances/test-app/logs", nil, "", 200))
	if len(logs) != len(report.Logs) {
		t.Fatalf("unexpected log count: %+v", logs)
	}
	for _, log := range logs {
		if log.Line != "value: [redacted]" {
			t.Fatalf("unexpected redaction: %+v", logs)
		}
	}
}
