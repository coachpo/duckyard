package agent

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"duckyard/internal/model"
)

func terminalRequest(task model.Task) model.TerminalRequest {
	return model.TerminalRequest{
		ID: "terminal_1", Deployment: task.Deployment,
		Target: model.TerminalTarget{ID: strings.Repeat("a", 64), Service: "web", Name: "dy-test-app-web-1"},
		Shell:  model.TerminalShellAuto,
		Rows:   24, Cols: 80,
	}
}

func TestTerminalTargetsIncludeRunningServicesOfDegradedDeployment(t *testing.T) {
	a, docker, install := testAgent(t)
	runTask(t, a, install)
	task := terminalRequest(install)
	other := model.TerminalTarget{ID: strings.Repeat("b", 64), Service: "web", Name: "dy-test-app-web-2"}
	docker.instances = []container{
		{ID: other.ID, Service: other.Service, Name: other.Name, State: "running", Labels: "com.docker.compose.oneoff=False"},
		{ID: strings.Repeat("c", 64), Service: "web", Name: "stopped", State: "exited"},
		{ID: strings.Repeat("d", 64), Service: "foreign", Name: "foreign", State: "running"},
		{ID: "abcd", Service: "web", Name: "truncated", State: "running"},
		{ID: strings.Repeat("e", 64), Service: "web", Name: "dy-test-app-web-run-1234", State: "running", Labels: "com.docker.compose.project=dy-test-app,com.docker.compose.oneoff=True"},
		{ID: task.Target.ID, Service: task.Target.Service, Name: task.Target.Name, State: "running", Labels: "com.docker.compose.project=dy-test-app,com.docker.compose.oneoff=False"},
	}
	report := (&monitor{}).snapshot(t.Context(), t.Context(), a, a.store.load(install.Deployment.ID))
	if report == nil || report.State != "degraded" ||
		!slices.Equal(report.TerminalTargets, []model.TerminalTarget{task.Target, other}) {
		t.Fatalf("report = %#v", report)
	}
}

func TestTerminalAdmissionUsesLocalPlacementAndGeneration(t *testing.T) {
	a, _, install := testAgent(t)
	runTask(t, a, install)
	valid := terminalRequest(install)
	for _, test := range []struct {
		name   string
		change func(*model.TerminalRequest)
	}{
		{"host", func(task *model.TerminalRequest) { task.Deployment.HostID = "other-host" }},
		{"instance", func(task *model.TerminalRequest) { task.Deployment.InstanceID = "other-instance" }},
		{"deployment", func(task *model.TerminalRequest) { task.Deployment.ID = "dep_other" }},
		{"project", func(task *model.TerminalRequest) { task.Deployment.ComposeProject = "dy-other" }},
		{"generation", func(task *model.TerminalRequest) { task.Deployment.Generation++ }},
		{"service", func(task *model.TerminalRequest) { task.Target.Service = "other" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			task := valid
			test.change(&task)
			if lease, reason := a.reserveTerminal(t.Context(), task); lease != nil || reason != "container_replaced" {
				t.Fatalf("invalid placement admitted: lease = %v, reason = %q", lease != nil, reason)
			}
		})
	}
	lease, reason := a.reserveTerminal(t.Context(), valid)
	if lease == nil {
		t.Fatalf("valid target rejected: %s", reason)
	}
	defer a.terminals.release(valid.ID, lease)
	if duplicate, reason := a.reserveTerminal(t.Context(), valid); duplicate != nil || reason != "setup_failed" {
		t.Fatalf("duplicate admission: lease = %v, reason = %q", duplicate != nil, reason)
	}
}

func TestDockerTerminalRequiresExactRunningComposeTarget(t *testing.T) {
	_, _, install := testAgent(t)
	task := terminalRequest(install)
	for _, test := range []struct {
		name, id, project, service, oneoff, state, reason string
	}{
		{"running", task.Target.ID, task.Deployment.ComposeProject, "web", "False", "running", ""},
		{"different ID", strings.Repeat("b", 64), task.Deployment.ComposeProject, "web", "False", "running", "container_replaced"},
		{"different project", task.Target.ID, "another-project", "web", "False", "running", "container_replaced"},
		{"different service", task.Target.ID, task.Deployment.ComposeProject, "worker", "False", "running", "container_replaced"},
		{"one-off", task.Target.ID, task.Deployment.ComposeProject, "web", "True", "running", "container_replaced"},
		{"paused", task.Target.ID, task.Deployment.ComposeProject, "web", "False", "paused", "container_stopped"},
		{"removed", "", "", "", "", "", "container_replaced"},
	} {
		t.Run(test.name, func(t *testing.T) {
			engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/containers/"+task.Target.ID+"/json" {
					t.Errorf("unexpected Docker request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if test.id == "" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Id": test.id,
					"Config": map[string]any{"Labels": map[string]string{
						"com.docker.compose.project": test.project,
						"com.docker.compose.service": test.service,
						"com.docker.compose.oneoff":  test.oneoff,
					}},
					"State": map[string]string{"Status": test.state},
				})
			}))
			defer engine.Close()
			transport := &http.Transport{
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, engine.Listener.Addr().String())
				},
			}
			defer transport.CloseIdleConnections()
			terminal := dockerTerminal{client: &http.Client{Transport: transport}, target: task}
			if reason := terminal.checkTarget(t.Context()); reason != test.reason {
				t.Errorf("reason = %q, want %q", reason, test.reason)
			}
		})
	}
}

func TestUninstallWaitsForTerminalCleanup(t *testing.T) {
	a, docker, install := testAgent(t)
	runTask(t, a, install)
	task := terminalRequest(install)
	lease, reason := a.reserveTerminal(t.Context(), task)
	if lease == nil {
		t.Fatalf("valid target rejected: %s", reason)
	}
	docker.onDown = func() {
		select {
		case <-lease.done:
		default:
			t.Error("Compose down ran before terminal cleanup")
		}
	}
	remove := install
	remove.Type, remove.DesiredState, remove.OperationID = "uninstall", "uninstalled", "op_uninstall"
	remove.Deployment.Generation++
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	results := make(chan model.TaskResult, 1)
	go func() {
		result, err := a.execute(ctx, remove)
		if err != nil {
			t.Error(err)
		}
		results <- result
	}()

	select {
	case <-lease.ctx.Done():
	case <-ctx.Done():
		t.Fatal("uninstall did not cancel the terminal")
	}
	second := task
	second.ID = "terminal_2"
	if next, reason := a.reserveTerminal(ctx, second); next != nil || reason != "container_stopped" {
		t.Errorf("admission during uninstall: lease = %v, reason = %q", next != nil, reason)
	}
	a.terminals.release(task.ID, lease)
	select {
	case result := <-results:
		if !result.Success {
			t.Fatalf("uninstall result = %#v", result)
		}
	case <-ctx.Done():
		t.Fatal("uninstall did not resume after terminal cleanup")
	}
}

func TestTerminalAttachDisconnectCancelsDockerOpening(t *testing.T) {
	a, _, install := testAgent(t)
	runTask(t, a, install)
	task := terminalRequest(install)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	opening := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != agentAPI+"/terminal/"+task.ID+"/stream" {
			t.Errorf("Unexpected attach path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		if err := wsjson.Write(ctx, conn, model.TerminalControl{Type: "start"}); err != nil {
			t.Error(err)
			return
		}
		select {
		case <-opening:
		case <-ctx.Done():
			t.Error("Agent did not start opening Docker")
		}
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
	server.StartTLS()
	defer server.Close()
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	a.client = controller{base: base, client: server.Client()}
	client := terminalStreamClient(a.client.client)
	defer client.CloseIdleConnections()
	a.serveTerminal(ctx, task, client, func(open context.Context, in model.TerminalRequest) (*dockerTerminal, string) {
		if in != task {
			t.Errorf("received task = %#v", in)
		}
		close(opening)
		<-open.Done()
		if ctx.Err() != nil {
			t.Error("WebSocket closure did not cancel Docker opening")
		}
		return nil, "setup_failed"
	})
	if ctx.Err() != nil {
		t.Fatal(ctx.Err())
	}
	if lease, reason := a.reserveTerminal(ctx, task); lease == nil {
		t.Fatalf("terminal reservation was not released: %s", reason)
	} else {
		a.terminals.release(task.ID, lease)
	}
}
