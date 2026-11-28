package server

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"duckyard/internal/model"
)

func newInheritanceFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	original := filepath.Join(f.config.CatalogDir, "whoami")
	manifest, err := os.ReadFile(filepath.Join(original, "app.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	compose, err := os.ReadFile(filepath.Join(original, "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	storageManifest := append(manifest, []byte(`  storage:
    - id: records
      type: directory
      mountPath: /records
      backup: true
`)...)
	storageCompose := append(compose, []byte(`    volumes:
      - '${HOMELAB_STORAGE_RECORDS}:/records'
`)...)
	managedCompose := append(slices.Clone(storageCompose), []byte(`    depends_on:
      setup:
        condition: service_completed_successfully
  setup:
    image: alpine:3.22.0
    x-duckyard-init: true
`)...)
	for _, variant := range []struct {
		id, version string
		compose     []byte
	}{
		{"whoami", "2.0.0", storageCompose},
		{"whoami", "3.0.0", managedCompose},
		{"other-whoami", "1.0.0", storageCompose},
	} {
		dir := filepath.Join(f.config.CatalogDir, variant.id+"-"+variant.version)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		app := bytes.Replace(storageManifest, []byte("  id: whoami\n"), []byte("  id: "+variant.id+"\n"), 1)
		app = bytes.Replace(app, []byte("  version: 1.0.0\n"), []byte("  version: "+variant.version+"\n"), 1)
		for name, body := range map[string][]byte{"app.yaml": app, "compose.yaml": variant.compose} {
			if err := os.WriteFile(filepath.Join(dir, name), body, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.stop()
	f.start()
	return f
}

const (
	nextOperation   = "/agent/operations/next"
	nextInheritance = nextOperation + "?dataInheritance=true"
)

type inheritanceTestHost struct {
	f     *fixture
	id    string
	agent *http.Client
}

func (f *fixture) enrollInheritanceHost(name string) inheritanceTestHost {
	f.t.Helper()
	id, cert := f.enroll(name)
	return inheritanceTestHost{f, id, f.tlsClient(cert)}
}

func (h inheritanceTestHost) heartbeat(inheritance, managedStartup bool) {
	h.f.t.Helper()
	h.f.request(h.agent, false, "POST", "/agent/heartbeat", model.Heartbeat{
		RuntimeStatus: "ready", DataInheritanceSupported: inheritance, ManagedStartupSupported: managedStartup,
	}, "", 204)
}

func (h inheritanceTestHost) input(id, version, from string, port int) installRequest {
	return installRequest{
		AppID: "whoami", Version: version, InstanceID: id, HostID: h.id, InheritDataFrom: from,
		Config: map[string]any{"API_TOKEN": "test-value", "HOST_PORT": port},
	}
}

func (h inheritanceTestHost) install(in installRequest, key string) string {
	h.f.t.Helper()
	return extract[map[string]string](h.f.t, h.f.request(h.f.client, true, "POST", "/instances", in, key, 202))["operationId"]
}

func (f *fixture) rejectInheritance(in installRequest, status int, code, detail string) {
	f.t.Helper()
	problem := extract[apiError](f.t, f.request(f.client, true, "POST", "/instances", in, "", status))
	if problem.Code != code || (detail != "" && !strings.Contains(problem.Detail, detail)) {
		f.t.Fatalf("rejected install returned %+v, want %s mentioning %q", problem, code, detail)
	}
	f.request(f.client, true, "GET", "/instances/"+in.InstanceID, nil, "", 404)
	ops := extract[[]model.Operation](f.t, f.request(f.client, true, "GET", "/operations?instanceId="+in.InstanceID, nil, "", 200))
	if len(ops) != 0 {
		f.t.Fatalf("rejected install enqueued operations: %+v", ops)
	}
}

func (h inheritanceTestHost) next(path, operationID string, chain ...string) model.Task {
	h.f.t.Helper()
	task := extract[model.Task](h.f.t, h.f.request(h.agent, false, "GET", path, nil, "", 200))
	if task.OperationID != operationID || !slices.Equal(task.InheritDeploymentIDs, chain) {
		h.f.t.Fatalf("got task %s with sources %v, want %s with sources %v", task.OperationID, task.InheritDeploymentIDs, operationID, chain)
	}
	return task
}

func (h inheritanceTestHost) finish(task model.Task, code string) {
	h.f.t.Helper()
	result := model.TaskResult{Generation: task.Deployment.Generation, Success: code == "", ErrorCode: code}
	if result.Success && task.Type != "uninstall" {
		result.Report = &model.InstanceReport{
			DeploymentID: task.Deployment.ID, Generation: task.Deployment.Generation,
			State: task.DesiredState, Health: "unknown",
		}
	}
	h.f.request(h.agent, false, "POST", "/agent/operations/"+task.OperationID+"/complete", result, "", 204)
}

func (h inheritanceTestHost) uninstall(id string) model.Task {
	h.f.t.Helper()
	removed := extract[map[string]string](h.f.t, h.f.request(h.f.client, true, "DELETE", "/instances/"+id, nil, "", 202))["operationId"]
	task := h.next(nextOperation, removed)
	if len(task.Plan.Storage) != 0 || len(task.Secrets) != 0 || len(task.Plan.Compose.Services["web"].Mounts) != 0 {
		h.f.t.Fatalf("uninstall retained storage or secrets: %+v", task)
	}
	h.finish(task, "")
	return task
}

func (h inheritanceTestHost) installAndRetire(in installRequest) model.Deployment {
	h.f.t.Helper()
	task := h.next(nextOperation, h.install(in, ""))
	h.finish(task, "")
	h.uninstall(in.InstanceID)
	return task.Deployment
}

func (h inheritanceTestHost) retained() []retainedDataSource {
	h.f.t.Helper()
	return extract[[]retainedDataSource](h.f.t, h.f.request(h.f.client, true, "GET",
		"/hosts/"+h.id+"/retained-data?packageId=whoami", nil, "", 200))
}

func (h inheritanceTestHost) wantOnlyRetained(deployment model.Deployment, version string) {
	h.f.t.Helper()
	got := h.retained()
	if len(got) != 1 || got[0].InstanceID != deployment.InstanceID || got[0].DeploymentID != deployment.ID ||
		got[0].PackageVersion != version || got[0].UpdatedAt.IsZero() {
		h.f.t.Fatalf("retained-data = %+v, want only %s/%s version %s with updatedAt", got, deployment.InstanceID, deployment.ID, version)
	}
}

func (f *fixture) storedOperation(id string) model.Operation {
	f.t.Helper()
	return extract[model.Operation](f.t, f.request(f.client, true, "GET", "/operations/"+id, nil, "", 200))
}

func TestRetainedDataInheritanceFlow(t *testing.T) {
	f := newInheritanceFixture(t)
	host := f.enrollInheritanceHost("Owner")
	otherHost := f.enrollInheritanceHost("Other Host")
	host.heartbeat(true, false)
	gotHost := extract[model.Host](t, f.request(f.client, true, "GET", "/hosts/"+host.id, nil, "", 200))
	if !gotHost.DataInheritanceSupported {
		t.Fatal("Host did not expose the Agent's data inheritance capability")
	}

	origin := host.installAndRetire(host.input("original", "2.0.0", "", 18081))
	otherHost.installAndRetire(otherHost.input("elsewhere", "2.0.0", "", 18081))
	host.installAndRetire(host.input("without-storage", "1.0.0", "", 18081))
	otherPackage := host.input("other-package", "1.0.0", "", 18081)
	otherPackage.AppID = "other-whoami"
	host.installAndRetire(otherPackage)
	active := host.input("active", "2.0.0", "", 18082)
	host.finish(host.next(nextOperation, host.install(active, "")), "")
	host.wantOnlyRetained(origin, "2.0.0")
	f.request(f.client, true, "GET", "/hosts/unknown/retained-data?packageId=whoami", nil, "", 404)

	const key = "data-inheritance-install"
	input := host.input("successor", "1.0.0", origin.InstanceID, 18081)
	id := host.install(input, key)
	task := host.next(nextInheritance, id, origin.ID)
	if len(task.Plan.Storage) != 0 {
		t.Fatalf("successor version should have no storage: %+v", task.Plan.Storage)
	}
	host.finish(task, "")
	reuse := host.input("cannot-reuse", "2.0.0", origin.InstanceID, 18083)
	f.rejectInheritance(reuse, 409, "INHERIT_SOURCE_CLAIMED", input.InstanceID)
	if retained := host.retained(); len(retained) != 0 {
		t.Fatalf("listed claimed, active, or unrelated retained data: %+v", retained)
	}

	host.heartbeat(false, false)
	if replay := host.install(input, key); replay != id {
		t.Fatalf("idempotent replay returned %q, want original operation %q", replay, id)
	}
	conflict := input
	conflict.InheritDataFrom = otherPackage.InstanceID
	problem := extract[apiError](t, f.request(f.client, true, "POST", "/instances", conflict, key, 409))
	if problem.Code != "IDEMPOTENCY_CONFLICT" {
		t.Fatalf("changed inheritance source on replay returned %+v", problem)
	}
	actions := "/instances/" + input.InstanceID + "/actions"
	start := map[string]string{"action": "start"}
	// The Host capability only admits new reuse. An inheriting instance keeps
	// operating, and the claim still holds back Agents that ignore its sources.
	started := extract[map[string]string](t, f.request(f.client, true, "POST", actions, start, "", 202))["operationId"]
	f.request(host.agent, false, "GET", nextOperation, nil, "", 204)
	host.finish(host.next(nextInheritance, started, origin.ID), "")
	host.heartbeat(true, false)
	for _, action := range []string{"stop", "start", "restart"} {
		actionID := extract[map[string]string](t, f.request(f.client, true, "POST", actions, map[string]string{"action": action}, "", 202))["operationId"]
		task := host.next(nextInheritance, actionID, origin.ID)
		if task.Type != action {
			t.Fatalf("expected %s task, got %s", action, task.Type)
		}
		host.finish(task, "")
	}
	configured := extract[map[string]string](t, f.request(f.client, true, "PATCH", "/instances/"+input.InstanceID+"/config", map[string]any{
		"expectedRevision": 1, "config": map[string]any{"HOSTNAME": "reconfigured"},
	}, "", 202))["operationId"]
	host.finish(host.next(nextInheritance, configured, origin.ID), "")

	host.heartbeat(false, false)
	host.uninstall(input.InstanceID)
	f.rejectInheritance(reuse, 409, "INHERIT_SOURCE_CLAIMED", input.InstanceID)
	host.wantOnlyRetained(task.Deployment, "1.0.0")
	host.heartbeat(true, false)
	continued := host.install(host.input("continued", "2.0.0", input.InstanceID, 18081), "")
	host.finish(host.next(nextInheritance, continued, task.Deployment.ID, origin.ID), "")
	if retained := host.retained(); len(retained) != 0 {
		t.Fatalf("listed already-claimed retained data: %+v", retained)
	}
}

func TestRetainedDataInheritanceRejectsWithoutConsumingSource(t *testing.T) {
	f := newInheritanceFixture(t)
	host := f.enrollInheritanceHost("Owner")
	otherHost := f.enrollInheritanceHost("Other Host")
	host.heartbeat(true, false)
	otherHost.heartbeat(true, false)
	origin := host.input("original", "2.0.0", "", 18081)
	active := host.next(nextOperation, host.install(origin, ""))
	host.finish(active, "")
	target := host.input("candidate", "1.0.0", origin.InstanceID, 18081)
	f.rejectInheritance(target, 409, "INHERIT_SOURCE_ACTIVE", "")
	host.uninstall(origin.InstanceID)

	missing := target
	missing.InheritDataFrom = "missing"
	f.rejectInheritance(missing, 404, "INHERIT_SOURCE_NOT_FOUND", "")
	wrongHost := target
	wrongHost.HostID = otherHost.id
	f.rejectInheritance(wrongHost, 422, "INHERIT_HOST_MISMATCH", "")
	wrongPackage := target
	wrongPackage.AppID = "other-whoami"
	f.rejectInheritance(wrongPackage, 422, "INHERIT_PACKAGE_MISMATCH", "")
	host.installAndRetire(host.input("without-storage", "1.0.0", "", 18081))
	noData := target
	noData.InheritDataFrom = "without-storage"
	f.rejectInheritance(noData, 422, "INHERIT_SOURCE_NO_DATA", "")
	host.heartbeat(false, false)
	f.rejectInheritance(target, 409, "AGENT_UPGRADE_REQUIRED", "")
	host.heartbeat(true, false)
	badConfig := target
	badConfig.Config = map[string]any{"API_TOKEN": true}
	f.rejectInheritance(badConfig, 422, "CONFIG_VALIDATION_FAILED", "")

	host.wantOnlyRetained(active.Deployment, "2.0.0")
	host.finish(host.next(nextInheritance, host.install(target, ""), active.Deployment.ID), "")
}

func TestRetainedDataInheritanceFromFailedSuccessor(t *testing.T) {
	f := newInheritanceFixture(t)
	host := f.enrollInheritanceHost("Owner")
	host.heartbeat(true, false)
	origin := host.installAndRetire(host.input("original", "2.0.0", "", 18081))
	input := host.input("failed-successor", "1.0.0", origin.InstanceID, 18081)
	id := host.install(input, "")
	first := host.next(nextInheritance, id, origin.ID)
	reuse := host.input("cannot-reuse", "2.0.0", origin.InstanceID, 18082)
	f.rejectInheritance(reuse, 409, "INHERIT_SOURCE_CLAIMED", input.InstanceID)
	host.finish(first, "INHERITED_DATA_MISSING")
	if op := f.storedOperation(id); op.Status != "failed" || op.ErrorCode != "INHERITED_DATA_MISSING" ||
		op.Failure != nil || !strings.Contains(op.Error, "Agent logs") {
		t.Fatalf("failed install lost the inherited-data error: %+v", op)
	}
	f.rejectInheritance(reuse, 409, "INHERIT_SOURCE_CLAIMED", input.InstanceID)
	if retained := host.retained(); len(retained) != 0 {
		t.Fatalf("claimed source or still-active failed successor was listed: %+v", retained)
	}

	retried := extract[map[string]string](t, f.request(f.client, true, "POST", "/instances/"+input.InstanceID+"/actions",
		map[string]string{"action": "start"}, "", 202))["operationId"]
	host.finish(host.next(nextInheritance, retried, origin.ID), "INHERITED_DATA_UNMOVABLE")
	if op := f.storedOperation(retried); op.Status != "failed" || op.ErrorCode != "INHERITED_DATA_UNMOVABLE" ||
		op.Failure != nil || !strings.Contains(op.Error, "Agent logs") {
		t.Fatalf("failed start lost the inherited-data error: %+v", op)
	}

	host.uninstall(input.InstanceID)
	f.rejectInheritance(reuse, 409, "INHERIT_SOURCE_CLAIMED", input.InstanceID)
	host.wantOnlyRetained(first.Deployment, "1.0.0")
	continued := host.install(host.input("continued", "2.0.0", input.InstanceID, 18081), "")
	host.finish(host.next(nextInheritance, continued, first.Deployment.ID, origin.ID), "")
}

func TestRetainedDataInheritanceRequiresSupportOnEachClaim(t *testing.T) {
	f := newInheritanceFixture(t)
	host := f.enrollInheritanceHost("Owner")
	host.heartbeat(true, true)
	origin := host.installAndRetire(host.input("original", "2.0.0", "", 18081))
	inherited := host.install(host.input("inherited", "3.0.0", origin.InstanceID, 18081), "")
	legacy := host.install(host.input("ordinary", "1.0.0", "", 18082), "")
	host.finish(host.next(nextOperation, legacy), "")
	if queued := f.storedOperation(inherited); queued.Status != "queued" || queued.StartedAt != nil {
		t.Fatalf("old Agent poll altered the incompatible queued operation: %+v", queued)
	}

	host.heartbeat(false, false)
	f.request(host.agent, false, "GET", nextInheritance, nil, "", 204)
	host.heartbeat(false, true)
	task := host.next(nextInheritance, inherited, origin.ID)
	if !task.Plan.RequiresManagedStartup() {
		t.Fatal("fixture must require both capabilities")
	}

	later := host.install(host.input("later", "1.0.0", "", 18083), "")
	f.request(host.agent, false, "GET", nextOperation, nil, "", 204)
	host.heartbeat(false, false)
	f.request(host.agent, false, "GET", nextInheritance, nil, "", 204)
	if queued := f.storedOperation(later); queued.Status != "queued" || queued.StartedAt != nil {
		t.Fatalf("poll without all capabilities bypassed the incompatible running operation: %+v", queued)
	}
	host.heartbeat(false, true)
	host.finish(host.next(nextInheritance, inherited, origin.ID), "")
	host.finish(host.next(nextOperation, later), "")
}
