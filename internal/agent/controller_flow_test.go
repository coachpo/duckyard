package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"duckyard/internal/model"
	"duckyard/internal/server"
)

type adminRequest func(method, path string, input any, want int, output any)

func connectFixtureServer(t *testing.T, a *agent, secret string) adminRequest {
	t.Helper()
	root := t.TempDir()
	pkg := filepath.Join(root, "catalog", "records")
	if err := os.MkdirAll(pkg, 0700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"app.yaml": `apiVersion: homelab.dev/v1
kind: App
metadata: {id: records, name: Records, version: 1.0.0}
spec:
  runtime: {type: docker-compose, file: compose.yaml}
  config:
    - {key: TITLE, label: Title, type: string, default: original}
    - {key: TOKEN, label: Token, type: secret, required: true}
    - {key: PORT, label: Port, type: integer, default: 8081}
  storage:
    - {id: data, type: directory, mountPath: /records, backup: true}
`,
		"compose.yaml": `services:
  web:
    image: example/records:1.0.0
    environment: {TITLE: '${TITLE}', TOKEN: '${TOKEN}'}
    volumes: ['${HOMELAB_DATA_DIR}:/records']
    ports: ['${PORT}:80']
`,
	} {
		if err := os.WriteFile(filepath.Join(pkg, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const password = "offline-test-password"
	state := filepath.Join(root, "state")
	s, err := server.Open(server.Config{
		StateDir: state, CatalogDir: filepath.Dir(pkg), Password: password, OfflineAfter: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	admin := func(method, path string, input any, want int, output any) {
		t.Helper()
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(method, "https://localhost/api/v1"+path, bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.SetBasicAuth("admin", password)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want || bytes.Contains(w.Body.Bytes(), []byte(secret)) {
			t.Fatalf("%s %s: HTTP %d (want %d) or unredacted response", method, path, w.Code, want)
		}
		if err := json.Unmarshal(w.Body.Bytes(), output); err != nil {
			t.Fatal(err)
		}
	}
	var enrollment struct{ Token string }
	admin("POST", "/hosts/enrollment-tokens", map[string]string{"name": "Fixture"}, 201, &enrollment)
	endpoint := httptest.NewUnstartedServer(s)
	endpoint.TLS = s.TLSConfig().Clone()
	endpoint.StartTLS()
	t.Cleanup(endpoint.Close)
	config := Config{ServerURL: endpoint.URL, CAFile: filepath.Join(state, "ca.crt"), StateDir: a.store.root, EnrollmentToken: enrollment.Token}
	ctrl, transport, err := newController(config)
	if err != nil {
		t.Fatal(err)
	}
	key, err := loadOrCreateKey(config.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	id, err := ctrl.enroll(t.Context(), config, key)
	transport.CloseIdleConnections()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair([]byte(id.Certificate), key)
	if err != nil {
		t.Fatal(err)
	}
	mtls := transport.Clone()
	mtls.TLSClientConfig.Certificates = []tls.Certificate{cert}
	t.Cleanup(mtls.CloseIdleConnections)
	ctrl.client.Transport = mtls
	a.hostID, a.client = id.HostID, ctrl
	if err := a.sendHeartbeat(t.Context(), model.Heartbeat{RuntimeStatus: "ready", DataInheritanceSupported: true}); err != nil {
		t.Fatal(err)
	}
	return admin
}

// Exercise the actual queue, release, receipt and API boundaries. Only the
// Docker runtime and the mount information are supplied by the test.
func TestRetainedDeploymentConfigRecovery(t *testing.T) {
	const secret = "test-only-marker"
	a, docker, _ := inheritanceAgent(t)
	admin := connectFixtureServer(t, a, secret)
	run := func(method, path string, body any, wantCode string) model.Instance {
		t.Helper()
		var accepted struct{ OperationID, InstanceID string }
		admin(method, path, body, 202, &accepted)
		var task model.Task
		status, err := a.client.request(t.Context(), "GET", "/operations/next?dataInheritance=true", nil, &task)
		if err != nil || status != 200 || task.OperationID != accepted.OperationID || task.Deployment.InstanceID != accepted.InstanceID {
			t.Fatalf("wrong task after %s %s: HTTP %d, %v", method, path, status, err)
		}
		result := runTask(t, a, task)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		a.deliver(ctx, task.Deployment.ID, task.OperationID, result)
		var op model.Operation
		admin("GET", "/operations/"+task.OperationID, nil, 200, &op)
		var instance model.Instance
		admin("GET", "/instances/"+accepted.InstanceID, nil, 200, &instance)
		if op.FinishedAt == nil || op.ErrorCode != wantCode || (op.Status == "succeeded") != (wantCode == "") ||
			instance.OperationID != op.ID || instance.OperationStatus != op.Status || instance.Generation != op.Generation {
			t.Fatalf("%s %s: operation %s/%s; instance generation %d, status %s", method, path, op.Status, op.ErrorCode, instance.Generation, instance.OperationStatus)
		}
		return instance
	}

	install := map[string]any{"appId": "records", "hostId": a.hostID, "instanceId": "original", "config": map[string]string{"TOKEN": secret}}
	original := run("POST", "/instances", install, "")
	writeStoredFile(t, filepath.Join(a.projects, original.DeploymentID), "data")
	run("DELETE", "/instances/original", nil, "")
	install["instanceId"], install["inheritDataFrom"] = "successor", original.ID
	active := run("POST", "/instances", install, "")
	storage := filepath.Join(a.projects, active.DeploymentID, "data", "data")
	requireStoredFile(t, filepath.Join(storage, "sentinel"), "data")
	install["instanceId"] = "duplicate"
	var problem struct{ Code string }
	admin("POST", "/instances", install, 409, &problem)
	if problem.Code != "INHERIT_SOURCE_CLAIMED" {
		t.Fatalf("duplicate inheritance: %s", problem.Code)
	}

	aside := filepath.Join(a.projects, "offline")
	if err := os.Rename(storage, aside); err != nil {
		t.Fatal(err)
	}
	patch := map[string]any{"expectedRevision": 1, "config": map[string]any{"TITLE": "updated", "PORT": 8082}}
	const path = "/instances/successor/config"
	failed := run("PATCH", path, patch, "AGENT_STORAGE_ERROR")
	if failed.Revision != 1 || failed.CurrentReleaseID != active.CurrentReleaseID || failed.Config["TITLE"] != "original" ||
		len(failed.Ports) != 1 || failed.Ports[0].Published != 8081 || len(failed.PendingPorts) != 0 {
		t.Fatal("failed storage check committed the candidate or retained its reservation")
	}
	requireMissingPath(t, storage)
	if err := os.Rename(aside, storage); err != nil {
		t.Fatal(err)
	}
	retried := run("PATCH", path, patch, "")
	if retried.Revision != 2 || retried.Config["TITLE"] != "updated" || retried.ObservedState != "running" ||
		len(retried.Ports) != 1 || retried.Ports[0].Published != 8082 {
		t.Fatal("configuration retry did not publish the new release")
	}
	containerID := strings.Repeat("b", 64)
	docker.failChange = retried.Generation + 1
	docker.onFailedUp = func() { docker.instances[0].ID = containerID }
	a.runtime = runtimeWithContainerErrors{docker, map[string]string{containerID: "binding failed " + secret}}
	patch["expectedRevision"] = 2
	patch["config"] = map[string]int{"PORT": 8083}
	rolledBack := run("PATCH", path, patch, "PORT_CONFLICT")
	if rolledBack.CurrentReleaseID != retried.CurrentReleaseID || rolledBack.ObservedState != "running" || rolledBack.Revision != 2 {
		t.Fatal("rollback lost the working release")
	}
	run("DELETE", "/instances/successor", nil, "")
	requireStoredFile(t, filepath.Join(storage, "sentinel"), "data")
	var history []model.Operation
	admin("GET", "/operations?instanceId=successor", nil, 200, &history)
	if len(history) != 5 || history[0].Type != "uninstall" || history[1].ID != rolledBack.OperationID ||
		history[1].Failure == nil || history[1].Failure.Diagnostic != "binding failed [redacted]" ||
		history[2].ID != retried.OperationID || history[3].ID != failed.OperationID || history[4].ID != active.OperationID {
		t.Fatal("retirement lost the scoped operation history or redacted diagnosis")
	}
	var events []model.OperationEvent
	admin("GET", "/operations/"+rolledBack.OperationID+"/events", nil, 200, &events)
	if len(events) == 0 {
		t.Fatal("missing operation events")
	}
	if last := events[len(events)-1]; last.Phase != "failed" || last.Failure == nil || last.Failure.Diagnostic != history[1].Failure.Diagnostic {
		t.Fatal("terminal event did not preserve the failure")
	}
}
