package server

import (
	"bufio"
	"net/http"
	"slices"
	"strings"
	"testing"

	"duckyard/internal/model"
)

// instanceFixture queues the install of test-app on an enrolled Host and acts as that Host's Agent.
type instanceFixture struct {
	*fixture
	agent            *http.Client
	installOperation string
}

func newInstanceFixture(t *testing.T) instanceFixture {
	t.Helper()
	f := newFixture(t)
	host, cert := f.enroll("Host")
	input := installRequest{AppID: "whoami", InstanceID: "test-app", HostID: host, Config: map[string]any{"API_TOKEN": "test-value"}}
	accepted := extract[map[string]string](t, f.request(f.client, true, http.MethodPost, "/instances", input, "", http.StatusAccepted))
	return instanceFixture{fixture: f, agent: f.tlsClient(cert), installOperation: accepted["operationId"]}
}

func (f instanceFixture) claim() model.Task {
	f.t.Helper()
	return extract[model.Task](f.t, f.request(f.agent, false, http.MethodGet, "/agent/operations/next", nil, "", http.StatusOK))
}

func (f instanceFixture) complete(task model.Task, success bool) {
	f.t.Helper()
	result := model.TaskResult{Generation: task.Deployment.Generation, Success: success}
	f.request(f.agent, false, http.MethodPost, "/agent/operations/"+task.OperationID+"/complete", result, "", http.StatusNoContent)
}

func (f instanceFixture) action(name string, status int) []byte {
	f.t.Helper()
	return f.request(f.client, true, http.MethodPost, "/instances/test-app/actions", map[string]string{"action": name}, "", status)
}

func (f instanceFixture) operationIDs() []string {
	f.t.Helper()
	ops := extract[[]model.Operation](f.t, f.request(f.client, true, http.MethodGet, "/operations?instanceId=test-app", nil, "", http.StatusOK))
	ids := make([]string, len(ops))
	for i, op := range ops {
		ids[i] = op.ID
	}
	return ids
}

// openOperationEvents subscribes to an operation's event stream. The Server reads the
// recorded events before it sends the greeting, so later events arrive through polling.
func (f instanceFixture) openOperationEvents(id string) *bufio.Scanner {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), http.MethodGet, f.http.URL+api+"/operations/"+id+"/events", nil)
	if err != nil {
		f.t.Fatal(err)
	}
	req.SetBasicAuth("admin", testPassword)
	req.Header.Set("Accept", "text/event-stream")
	response, err := f.client.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { response.Body.Close() })
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
		f.t.Fatalf("event stream returned %s, %s", response.Status, response.Header.Get("Content-Type"))
	}
	stream := bufio.NewScanner(response.Body)
	if !stream.Scan() || stream.Text() != ": connected" {
		f.t.Fatalf("missing stream greeting: %q, %v", stream.Text(), stream.Err())
	}
	return stream
}

// readOperationEvents returns the phases delivered until the Server closes the stream.
func readOperationEvents(t *testing.T, stream *bufio.Scanner) []string {
	t.Helper()
	var delivered []string
	var previous string
	for stream.Scan() {
		if data, ok := strings.CutPrefix(stream.Text(), "data: "); ok {
			if previous != "event: operation" {
				t.Fatalf("event data follows %q, want the operation event type", previous)
			}
			delivered = append(delivered, extract[model.OperationEvent](t, []byte(data)).Phase)
		}
		previous = stream.Text()
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("stream did not close after %v: %v", delivered, err)
	}
	return delivered
}

func TestConfigPatchRejectsImmutableFieldWithoutOperation(t *testing.T) {
	f := newInstanceFixture(t)
	f.complete(f.claim(), true)
	history := f.operationIDs()
	// The whole patch is rejected, including its valid HOSTNAME change.
	patch := map[string]any{"expectedRevision": 1, "config": map[string]any{"HOSTNAME": "renamed.home.arpa", "APP_PORT": 8080}}
	problem := extract[apiError](t, f.request(f.client, true, http.MethodPatch, "/instances/test-app/config", patch, "", http.StatusUnprocessableEntity))
	if problem.Code != "IMMUTABLE_CONFIG" {
		t.Fatalf("got %s, want IMMUTABLE_CONFIG", problem.Code)
	}
	if got := f.operationIDs(); !slices.Equal(got, history) {
		t.Fatalf("rejected patch changed the operations from %v to %v", history, got)
	}
}

func TestOperationHistoryFiltersBeforeLimitAndIncludesRetiredInstances(t *testing.T) {
	f := newInstanceFixture(t)
	install := f.claim()
	f.complete(install, true)
	const path = "/instances/test-app"
	problem := extract[apiError](t, f.request(f.client, true, "DELETE", path+"?purge=true", nil, "", 422))
	if problem.Code != "INVALID_ACTION" || !slices.Equal(f.operationIDs(), []string{install.OperationID}) {
		t.Fatal("a rejected purge changed the history")
	}
	f.request(f.client, true, "DELETE", path, nil, "", 202)
	uninstall := f.claim()
	f.complete(uninstall, true)
	reuseID := installRequest{AppID: "whoami", InstanceID: install.Deployment.InstanceID, HostID: install.Deployment.HostID,
		Config: map[string]any{"API_TOKEN": "fixture"}}
	if got := extract[apiError](t, f.request(f.client, true, "POST", "/instances", reuseID, "", 409)); got.Code != "INSTANCE_EXISTS" {
		t.Fatalf("reusing retired ID: %s", got.Code)
	}

	// Fill the global window with a different application's operations.
	other := reuseID
	other.InstanceID = "other"
	f.request(f.client, true, "POST", "/instances", other, "", 202)
	f.complete(f.claim(), true)
	for range 99 {
		f.request(f.client, true, "POST", "/instances/other/actions", map[string]string{"action": "restart"}, "", 202)
		f.complete(f.claim(), true)
	}
	items := extract[[]model.Operation](t, f.request(f.client, true, "GET", "/operations", nil, "", 200))
	if len(items) != 100 || items[0].Generation != 100 || items[99].Generation != 1 || items[99].InstanceID != other.InstanceID {
		t.Fatal("global history did not return the latest 100 operations in descending order")
	}
	if got := f.operationIDs(); !slices.Equal(got, []string{uninstall.OperationID, install.OperationID}) {
		t.Fatalf("retired instance lost its history outside the global window: %v", got)
	}
	f.request(f.client, true, "GET", "/operations/"+install.OperationID+"/events", nil, "", 200)
}

func TestRestartRequiresRunningDesiredState(t *testing.T) {
	f := newInstanceFixture(t)
	f.complete(f.claim(), true)
	f.action("stop", http.StatusAccepted)
	f.complete(f.claim(), true)
	history := f.operationIDs()
	if problem := extract[apiError](t, f.action("restart", http.StatusConflict)); problem.Code != "INSTANCE_STOPPED" {
		t.Fatalf("got %s, want INSTANCE_STOPPED", problem.Code)
	}
	if got := f.operationIDs(); !slices.Equal(got, history) {
		t.Fatalf("rejected restart changed the operations from %v to %v", history, got)
	}
	// No observation is reported, so only the desired state set by start allows the restart.
	f.action("start", http.StatusAccepted)
	f.complete(f.claim(), true)
	f.action("restart", http.StatusAccepted)
}

func TestOperationEventStreamEndsAfterTerminalPhase(t *testing.T) {
	f := newInstanceFixture(t)
	follow := func(id string, success bool, progress ...string) []string {
		t.Helper()
		stream := f.openOperationEvents(id)
		task := f.claim()
		if task.OperationID != id {
			t.Fatalf("claimed %s, want %s", task.OperationID, id)
		}
		for _, phase := range progress {
			event := model.OperationEvent{Generation: task.Deployment.Generation, Phase: phase}
			f.request(f.agent, false, http.MethodPost, "/agent/operations/"+id+"/events", event, "", http.StatusNoContent)
		}
		f.complete(task, success)
		return readOperationEvents(t, stream)
	}

	want := []string{"queued", "claimed", "preparing", "pulling_images", "applying", "checking_health", "succeeded"}
	if got := follow(f.installOperation, true, "preparing", "pulling_images", "applying", "checking_health"); !slices.Equal(got, want) {
		t.Fatalf("install stream delivered %v, want %v", got, want)
	}
	if got := readOperationEvents(t, f.openOperationEvents(f.installOperation)); !slices.Equal(got, want) {
		t.Fatalf("stream of the finished install delivered %v, want %v", got, want)
	}
	restart := extract[map[string]string](t, f.action("restart", http.StatusAccepted))["operationId"]
	want = []string{"queued", "claimed", "preparing", "applying", "failed"}
	if got := follow(restart, false, "preparing", "applying"); !slices.Equal(got, want) {
		t.Fatalf("restart stream delivered %v, want %v", got, want)
	}
}
