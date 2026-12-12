package server

import (
	"database/sql"
	"net/http"
	"testing"

	"duckyard/internal/model"
)

func (f *fixture) operationRecord(id string) string {
	f.t.Helper()
	path := "/operations/" + id
	return string(f.request(f.client, true, http.MethodGet, path, nil, "", http.StatusOK)) +
		string(f.request(f.client, true, http.MethodGet, path+"/events", nil, "", http.StatusOK))
}

func TestOperationEventsRequireAssignedHostGenerationAndClaim(t *testing.T) {
	f := newFixture(t)
	hostID, cert := f.enroll("Assigned Host")
	_, otherCert := f.enroll("Other Host")
	owner, other := f.tlsClient(cert), f.tlsClient(otherCert)
	input := installRequest{AppID: "whoami", InstanceID: "test-app", HostID: hostID, Config: map[string]any{"API_TOKEN": "test-value"}}
	f.request(f.client, true, http.MethodPost, "/instances", input, "", http.StatusAccepted)
	install := extract[model.Task](t, f.request(owner, false, http.MethodGet, nextOperation, nil, "", http.StatusOK))
	result := model.TaskResult{Generation: install.Deployment.Generation, Success: true}
	f.request(owner, false, http.MethodPost, "/agent/operations/"+install.OperationID+"/complete", result, "", http.StatusNoContent)
	restart := extract[map[string]string](t, f.request(f.client, true, http.MethodPost, "/instances/test-app/actions",
		map[string]string{"action": "restart"}, "", http.StatusAccepted))["operationId"]
	generation := f.storedOperation(restart).Generation
	path := "/agent/operations/" + restart + "/events"
	reject := func(client *http.Client, body any, status int, code string) {
		t.Helper()
		before := f.operationRecord(restart)
		problem := extract[apiError](t, f.request(client, false, http.MethodPost, path, body, "", status))
		if problem.Code != code {
			t.Errorf("event %+v: got %s, want %s", body, problem.Code, code)
		}
		if after := f.operationRecord(restart); after != before {
			t.Errorf("rejected event %+v changed the operation:\n%s\nwant:\n%s", body, after, before)
		}
	}

	applying := model.OperationEvent{Generation: generation, Phase: "applying"}
	reject(owner, applying, http.StatusConflict, "OPERATION_NOT_CLAIMED")
	if task := extract[model.Task](t, f.request(owner, false, http.MethodGet, nextOperation, nil, "", http.StatusOK)); task.OperationID != restart {
		t.Fatalf("claimed %q, want %q", task.OperationID, restart)
	}
	reject(other, applying, http.StatusNotFound, "NOT_FOUND")
	for _, mismatched := range []int64{install.Deployment.Generation, generation + 1} {
		reject(owner, model.OperationEvent{Generation: mismatched, Phase: applying.Phase}, http.StatusConflict, "STALE_GENERATION")
	}
	for _, phase := range []string{"", "succeeded", "failed"} {
		reject(owner, model.OperationEvent{Generation: generation, Phase: phase}, http.StatusUnprocessableEntity, "INVALID_OPERATION_PHASE")
	}
	reject(owner, map[string]any{"deploymentGeneration": generation, "phase": applying.Phase, "status": "succeeded"}, http.StatusBadRequest, "INVALID_JSON")
	reject(owner, nil, http.StatusUnsupportedMediaType, "JSON_REQUIRED")

	f.request(owner, false, http.MethodPost, path, applying, "", http.StatusNoContent)
	op := f.storedOperation(restart)
	events := extract[[]model.OperationEvent](t, f.request(f.client, true, http.MethodGet, "/operations/"+restart+"/events", nil, "", http.StatusOK))
	if last := events[len(events)-1]; op.Status != "running" || op.Phase != applying.Phase || last.Phase != applying.Phase || last.Generation != generation {
		t.Fatalf("accepted event did not advance the operation: %+v, events %+v", op, events)
	}
}

func TestReplayedAndLateOperationEventsLeaveOperationUnchanged(t *testing.T) {
	f := newFixture(t)
	hostID, cert := f.enroll("Host")
	agent := f.tlsClient(cert)
	input := installRequest{AppID: "whoami", InstanceID: "test-app", HostID: hostID, Config: map[string]any{"API_TOKEN": "test-value"}}
	f.request(f.client, true, http.MethodPost, "/instances", input, "", http.StatusAccepted)
	task := extract[model.Task](t, f.request(agent, false, http.MethodGet, nextOperation, nil, "", http.StatusOK))
	base := "/agent/operations/" + task.OperationID
	report := func(phase string) {
		t.Helper()
		event := model.OperationEvent{Generation: task.Deployment.Generation, Phase: phase}
		f.request(agent, false, http.MethodPost, base+"/events", event, "", http.StatusNoContent)
	}
	ignored := func(phase string) {
		t.Helper()
		before := f.operationRecord(task.OperationID)
		report(phase)
		if after := f.operationRecord(task.OperationID); after != before {
			t.Fatalf("%s event changed the operation:\n%s\nwant:\n%s", phase, after, before)
		}
	}

	report("preparing")
	report("applying")
	op := extract[model.Operation](t, f.request(f.client, true, http.MethodGet, "/operations/"+task.OperationID, nil, "", http.StatusOK))
	if op.Phase != "applying" {
		t.Fatalf("phase = %q, want applying", op.Phase)
	}
	ignored("applying")
	ignored("preparing")
	ignored("pulling_images")
	result := model.TaskResult{Generation: task.Deployment.Generation, Success: true}
	f.request(agent, false, http.MethodPost, base+"/complete", result, "", http.StatusNoContent)
	ignored("checking_health")
}

func TestOperationEventsRespectProgressRecordedBeforeARewind(t *testing.T) {
	f := newFixture(t)
	hostID, cert := f.enroll("Host")
	agent := f.tlsClient(cert)
	input := installRequest{AppID: "whoami", InstanceID: "test-app", HostID: hostID, Config: map[string]any{"API_TOKEN": "test-value"}}
	f.request(f.client, true, http.MethodPost, "/instances", input, "", http.StatusAccepted)
	task := extract[model.Task](t, f.request(agent, false, http.MethodGet, nextOperation, nil, "", http.StatusOK))
	report := func(phase string) {
		t.Helper()
		event := model.OperationEvent{Generation: task.Deployment.Generation, Phase: phase}
		f.request(agent, false, http.MethodPost, "/agent/operations/"+task.OperationID+"/events", event, "", http.StatusNoContent)
	}

	report("applying")
	// An earlier server recorded the late preparing event and rewound the active operation.
	op := f.storedOperation(task.OperationID)
	op.Phase = "preparing"
	if err := f.server.store.transaction(t.Context(), func(tx *sql.Tx) error {
		return persistOperation(tx, op, "Preparing deployment files.")
	}); err != nil {
		t.Fatal(err)
	}

	for _, phase := range []string{"pulling_images", "applying"} {
		before := f.operationRecord(task.OperationID)
		report(phase)
		if after := f.operationRecord(task.OperationID); after != before {
			t.Errorf("%s event changed the operation:\n%s\nwant:\n%s", phase, after, before)
		}
	}
	report("checking_health")
	if op := f.storedOperation(task.OperationID); op.Phase != "checking_health" {
		t.Fatalf("phase = %q, want checking_health", op.Phase)
	}
	events := extract[[]model.OperationEvent](t, f.request(f.client, true, http.MethodGet, "/operations/"+task.OperationID+"/events", nil, "", http.StatusOK))
	if last := events[len(events)-1]; last.Phase != "checking_health" || last.Generation != task.Deployment.Generation {
		t.Fatalf("event = %+v, want checking_health for generation %d", last, task.Deployment.Generation)
	}
}
