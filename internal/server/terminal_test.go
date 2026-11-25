package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"duckyard/internal/model"
	"github.com/coder/websocket"
)

type terminalFixture struct {
	*fixture
	agent   *http.Client
	other   *http.Client
	login   *http.Cookie
	install model.Task
	path    string
	target  model.TerminalTarget
}

func newTerminalFixture(t *testing.T) terminalFixture {
	t.Helper()
	f := newFixture(t)
	host, cert := f.enroll("Terminal Host")
	_, other := f.enroll("Other Host")
	instance := installStreamFixture(t, f, host)
	agent := f.tlsClient(cert)
	install := extract[model.Task](t, f.request(agent, false, http.MethodGet, "/agent/operations/next", nil, "", http.StatusOK))
	return terminalFixture{
		fixture: f, agent: agent, other: f.tlsClient(other), login: loginCookie(t, f), install: install,
		path: "/instances/" + instance.ID + "/terminal", target: model.TerminalTarget{ID: strings.Repeat("a", 64), Service: "web", Name: "example-web-1"},
	}
}

func (f terminalFixture) observe(runtime string, supported bool, targets ...model.TerminalTarget) {
	f.t.Helper()
	report := model.InstanceReport{
		DeploymentID: f.install.Deployment.ID, Generation: f.install.Deployment.Generation,
		State: "degraded", Health: "unhealthy", TerminalTargets: targets,
	}
	f.request(f.agent, false, http.MethodPost, "/agent/heartbeat", model.Heartbeat{
		RuntimeStatus: runtime, TerminalSupported: supported, Instances: []model.InstanceReport{report},
	}, "", http.StatusNoContent)
}

func (f terminalFixture) completeInstall() {
	f.t.Helper()
	f.request(f.agent, false, http.MethodPost, "/agent/operations/"+f.install.OperationID+"/complete",
		model.TaskResult{Generation: f.install.Deployment.Generation, Success: true}, "", http.StatusNoContent)
}

func (f terminalFixture) create(login *http.Cookie, generation int64, containerID string, status int, shell ...any) []byte {
	f.t.Helper()
	body := map[string]any{"generation": generation, "containerId": containerID, "rows": 27, "cols": 101}
	if len(shell) != 0 {
		body["shell"] = shell[0]
	}
	req, err := http.NewRequest(http.MethodPost, f.http.URL+api+f.path, bytes.NewReader(encode(body)))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if login != nil {
		req.AddCookie(login)
	} else {
		req.SetBasicAuth("admin", testPassword)
	}
	res, err := f.client.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil || status != res.StatusCode {
		f.t.Fatalf("terminal creation = %d, %v, %s, want %d", res.StatusCode, err, data, status)
	}
	return data
}

func (f terminalFixture) open(client *http.Client, path, origin string, cookie *http.Cookie, status int) *websocket.Conn {
	f.t.Helper()
	headers := http.Header{}
	if origin != "" {
		headers.Set("Origin", origin)
	}
	if cookie != nil {
		headers.Set("Cookie", cookie.String())
	}
	conn, response, err := websocket.Dial(f.t.Context(), f.http.URL+api+path, &websocket.DialOptions{HTTPClient: client, HTTPHeader: headers})
	if response == nil || response.StatusCode != status || (err == nil) != (status == http.StatusSwitchingProtocols) {
		f.t.Fatalf("websocket %s = %v, %v, want %d", path, response, err, status)
	}
	if conn != nil {
		f.t.Cleanup(func() { _ = conn.CloseNow() })
	}
	return conn
}

func readTerminalFrame(t *testing.T, conn *websocket.Conn, kind websocket.MessageType) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	got, data, err := conn.Read(ctx)
	if err != nil || got != kind {
		t.Fatalf("terminal frame type = %v, %v, want %v", got, err, kind)
	}
	return data
}

func TestTerminalTargetsRequireCurrentObservationAndAgentSupport(t *testing.T) {
	f := newTerminalFixture(t)
	check := func(status string, targets int) {
		t.Helper()
		view := extract[terminalTargets](t, f.request(f.client, true, http.MethodGet, f.path, nil, "", http.StatusOK))
		if view.Status != status || len(view.Targets) != targets || view.Generation != f.install.Deployment.Generation {
			t.Fatalf("terminal view = %+v, want %s with %d targets", view, status, targets)
		}
	}
	check("host_offline", 0)
	f.observe("ready", false, f.target)
	check("agent_unsupported", 0)
	f.observe("not_ready", true, f.target)
	check("runtime_unavailable", 0)
	f.observe("ready", true, f.target)
	check("operation_in_progress", 0)
	f.completeInstall()
	check("ready", 1) // The running target remains selectable in a Degraded instance.
	replacement := f.target
	replacement.ID = strings.Repeat("b", 64)
	f.observe("ready", true, replacement)
	stale := f.create(f.login, f.install.Deployment.Generation, f.target.ID, http.StatusConflict)
	if p := extract[apiError](t, stale); p.Code != "CONTAINER_REPLACED" {
		t.Fatalf("stale container with a same-named replacement = %s", p.Code)
	}
	f.observe("ready", true)
	check("no_running_containers", 0)
}

func TestTerminalAttachmentBindingAndFrames(t *testing.T) {
	f := newTerminalFixture(t)
	f.completeInstall()
	f.observe("ready", true, f.target)
	generation := f.install.Deployment.Generation
	f.create(nil, generation, f.target.ID, http.StatusUnauthorized)
	for _, invalid := range []any{"", "fish", "/bin/bash", "bash -l", nil, 123} {
		body := f.create(f.login, generation, f.target.ID, http.StatusUnprocessableEntity, invalid)
		if got := extract[apiError](t, body); got.Code != "INVALID_TERMINAL_REQUEST" {
			t.Fatalf("shell %v: error = %+v", invalid, got)
		}
	}
	created := f.create(f.login, generation, f.target.ID, http.StatusCreated, "bash")
	id := extract[map[string]string](t, created)["id"]
	browserPath := f.path + "/" + id + "/stream"
	agentPath := "/agent/terminal/" + id + "/stream"
	f.open(f.client, browserPath, "https://other.example", f.login, http.StatusForbidden)
	f.open(f.client, browserPath, "", f.login, http.StatusForbidden)
	f.open(f.client, browserPath, f.http.URL, nil, http.StatusUnauthorized)
	f.open(f.client, browserPath, f.http.URL, loginCookie(t, f.fixture), http.StatusNotFound)
	f.open(f.client, strings.Replace(browserPath, "stream-app", "other-instance", 1), f.http.URL, f.login, http.StatusNotFound)
	f.open(f.agent, agentPath, "", nil, http.StatusNotFound)
	browser := f.open(f.client, browserPath, f.http.URL, f.login, http.StatusSwitchingProtocols)
	f.open(f.client, browserPath, f.http.URL, f.login, http.StatusConflict)
	f.request(f.agent, false, http.MethodHead, "/agent/terminal/next", nil, "", http.StatusMethodNotAllowed)
	request := extract[model.TerminalRequest](t, f.request(f.agent, false, http.MethodGet, "/agent/terminal/next", nil, "", http.StatusOK))
	if request.ID != id || request.Deployment != f.install.Deployment || request.Target != f.target || request.Shell != "bash" || request.Rows != 27 || request.Cols != 101 {
		t.Fatalf("claimed request = %+v", request)
	}
	f.open(f.client, agentPath, "", nil, http.StatusUnauthorized)
	f.open(f.other, agentPath, "", nil, http.StatusNotFound)
	agent := f.open(f.agent, agentPath, "", nil, http.StatusSwitchingProtocols)
	f.open(f.agent, agentPath, "", nil, http.StatusConflict)
	if start := extract[model.TerminalControl](t, readTerminalFrame(t, agent, websocket.MessageText)); start.Type != "start" {
		t.Fatalf("Agent start control = %+v", start)
	}
	write := func(conn *websocket.Conn, kind websocket.MessageType, bytes []byte) {
		t.Helper()
		if err := sendTerminal(t.Context(), conn, kind, bytes); err != nil {
			t.Fatal(err)
		}
	}
	wantReady := model.TerminalControl{Type: "ready", ShellPath: "/usr/bin/bash"}
	write(agent, websocket.MessageText, encode(wantReady))
	if ready := extract[model.TerminalControl](t, readTerminalFrame(t, browser, websocket.MessageText)); ready != wantReady {
		t.Fatalf("Browser ready control = %+v", ready)
	}
	resize := model.TerminalControl{Type: "resize", Rows: 34, Cols: 98}
	write(browser, websocket.MessageText, encode(resize))
	if got := extract[model.TerminalControl](t, readTerminalFrame(t, agent, websocket.MessageText)); got != resize {
		t.Fatalf("remote resize = %+v, want %+v", got, resize)
	}
	input, output := []byte{3, 0}, []byte{255, 0, 1}
	write(browser, websocket.MessageBinary, input)
	write(agent, websocket.MessageBinary, output)
	if got := readTerminalFrame(t, agent, websocket.MessageBinary); !bytes.Equal(got, input) {
		t.Fatalf("Agent input = %v, want %v", got, input)
	}
	if got := readTerminalFrame(t, browser, websocket.MessageBinary); !bytes.Equal(got, output) {
		t.Fatalf("Browser output = %v, want %v", got, output)
	}
	exitCode := 7
	write(agent, websocket.MessageText, encode(model.TerminalControl{Type: "exit", Reason: "exited", ExitCode: &exitCode}))
	if exit := extract[model.TerminalControl](t, readTerminalFrame(t, browser, websocket.MessageText)); exit.Type != "exit" || exit.Reason != "exited" || exit.ExitCode == nil || *exit.ExitCode != exitCode {
		t.Fatalf("Browser exit = %+v", exit)
	}
}

func TestTerminalRevocationDisconnectsAgent(t *testing.T) {
	for _, name := range []string{"no_shell", "shell_unavailable", "unrequested_shell", "logout", "expiry", "restart", "browser_disconnect", "agent_disconnect", "server_close"} {
		t.Run(name, func(t *testing.T) {
			f := newTerminalFixture(t)
			f.completeInstall()
			f.observe("ready", true, f.target)
			generation := f.install.Deployment.Generation
			if name == "expiry" {
				key := fingerprint([]byte(f.login.Value))
				f.server.mu.Lock()
				f.server.sessions[key].cancel()
				ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
				defer cancel()
				f.server.sessions[key] = adminSession{ctx: ctx, cancel: cancel}
				f.server.mu.Unlock()
			}
			shell := []any(nil)
			if name == "shell_unavailable" || name == "unrequested_shell" {
				shell = []any{"ash"}
			}
			id := extract[map[string]string](t, f.create(f.login, generation, f.target.ID, http.StatusCreated, shell...))["id"]
			browser := f.open(f.client, f.path+"/"+id+"/stream", f.http.URL, f.login, http.StatusSwitchingProtocols)
			request := extract[model.TerminalRequest](t, f.request(f.agent, false, http.MethodGet, "/agent/terminal/next", nil, "", http.StatusOK))
			if len(shell) == 0 && request.Shell != model.TerminalShellAuto {
				t.Fatalf("default shell = %q", request.Shell)
			}
			agent := f.open(f.agent, "/agent/terminal/"+id+"/stream", "", nil, http.StatusSwitchingProtocols)
			readTerminalFrame(t, agent, websocket.MessageText)
			var reason string
			switch name {
			case "no_shell", "shell_unavailable":
				if err := sendTerminal(t.Context(), agent, websocket.MessageText, encode(terminalExit(name))); err != nil {
					t.Fatal(err)
				}
				reason = name
			case "unrequested_shell":
				if err := sendTerminal(t.Context(), agent, websocket.MessageText, encode(model.TerminalControl{Type: "ready", ShellPath: "/bin/sh"})); err != nil {
					t.Fatal(err)
				}
				reason = "invalid_protocol"
			case "logout":
				if res := sessionRequest(t, f.fixture, http.MethodDelete, "/session", f.login, false); res.StatusCode != http.StatusNoContent {
					t.Fatalf("logout = %s", res.Status)
				}
				reason = "login_ended"
			case "expiry":
				reason = "login_ended"
			case "restart":
				f.request(f.client, true, http.MethodPost, "/instances/stream-app/actions", map[string]string{"action": "restart"}, "", http.StatusAccepted)
				stale := f.create(f.login, generation, f.target.ID, http.StatusConflict)
				if p := extract[apiError](t, stale); p.Code != "CONTAINER_REPLACED" {
					t.Fatalf("stale generation = %s", p.Code)
				}
				f.open(f.client, f.path+"/"+id+"/stream", f.http.URL, f.login, http.StatusNotFound)
				reason = "deployment_changed"
			case "browser_disconnect":
				_ = browser.CloseNow()
			case "agent_disconnect":
				_ = agent.CloseNow()
				reason = "agent_disconnected"
			case "server_close":
				f.server.Close()
				reason = "server_closed"
			}
			if reason != "" {
				if exit := extract[model.TerminalControl](t, readTerminalFrame(t, browser, websocket.MessageText)); exit != terminalExit(reason) {
					t.Fatalf("Browser exit = %+v, want %s", exit, reason)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if _, _, err := agent.Read(ctx); err == nil || ctx.Err() != nil {
				t.Fatalf("Agent should be disconnected, read error = %v, timer error = %v", err, ctx.Err())
			}
		})
	}
}
