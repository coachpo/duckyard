package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"duckyard/internal/apppackage"
	"duckyard/internal/model"
)

const terminalIOTimeout = 5 * time.Second

type terminalLease struct {
	deploymentID string
	ctx          context.Context
	cancel       context.CancelFunc
	done         chan struct{}
}

type terminalSessions struct {
	mu       sync.Mutex
	active   map[string]*terminalLease
	changing map[string]bool
}

func runningTerminalTargets(plan apppackage.Plan, containers []container) []model.TerminalTarget {
	var targets []model.TerminalTarget
	for _, c := range containers {
		if _, known := plan.Compose.Services[c.Service]; !known || c.State != "running" ||
			c.Name == "" || !model.ValidTerminalContainer(c.ID) {
			continue
		}
		if slices.ContainsFunc(strings.Split(c.Labels, ","), func(label string) bool {
			return strings.EqualFold(label, composeOneOffLabel+"=false")
		}) {
			targets = append(targets, model.TerminalTarget{ID: c.ID, Service: c.Service, Name: c.Name})
		}
	}
	slices.SortFunc(targets, func(a, b model.TerminalTarget) int {
		return cmp.Or(cmp.Compare(a.Service, b.Service), cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	return targets
}

func (a *agent) reserveTerminal(ctx context.Context, task model.TerminalRequest) (*terminalLease, string) {
	t := &a.terminals
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.changing[task.Deployment.ID] {
		return nil, "container_stopped"
	}
	record := a.store.load(task.Deployment.ID)
	if task.Deployment != record.Deployment || task.Deployment.HostID != a.hostID {
		return nil, "container_replaced"
	}
	if record.Runtime == nil || record.Operation.Result == nil {
		return nil, "container_stopped"
	}
	if _, managed := record.Runtime.Plan.Compose.Services[task.Target.Service]; !managed {
		return nil, "container_replaced"
	}
	if t.active[task.ID] != nil {
		return nil, "setup_failed"
	}
	if t.active == nil {
		t.active = make(map[string]*terminalLease)
	}
	sessionCtx, cancel := context.WithCancel(ctx)
	lease := &terminalLease{deploymentID: task.Deployment.ID, ctx: sessionCtx, cancel: cancel, done: make(chan struct{})}
	t.active[task.ID] = lease
	return lease, ""
}

func (t *terminalSessions) release(id string, lease *terminalLease) {
	lease.cancel()
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.active, id)
	close(lease.done)
}

func (t *terminalSessions) pause(ctx context.Context, deploymentID string) (func(), error) {
	t.mu.Lock()
	if t.changing == nil {
		t.changing = make(map[string]bool)
	}
	t.changing[deploymentID] = true
	var pending []<-chan struct{}
	for _, lease := range t.active {
		if lease.deploymentID == deploymentID {
			lease.cancel()
			pending = append(pending, lease.done)
		}
	}
	t.mu.Unlock()
	resume := func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		delete(t.changing, deploymentID)
	}
	// Docker cleanup completes before the lifecycle command can change the container.
	for _, done := range pending {
		select {
		case <-done:
		case <-ctx.Done():
			resume()
			return nil, ctx.Err()
		}
	}
	return resume, nil
}

func (a *agent) pollTerminals(ctx context.Context, openTerminal func(context.Context, model.TerminalRequest) (*dockerTerminal, string)) {
	client := terminalStreamClient(a.client.client)
	defer client.CloseIdleConnections()
	var sessions sync.WaitGroup
	defer sessions.Wait()
	delay := time.Second
	for ctx.Err() == nil {
		var task model.TerminalRequest
		poll, cancel := context.WithTimeout(ctx, 6*time.Second)
		status, err := a.client.request(poll, http.MethodGet, "/terminal/next", nil, &task)
		cancel()
		if err != nil {
			wait(ctx, delay)
			delay = min(delay*2, 15*time.Second)
			continue
		}
		delay = time.Second
		if status != http.StatusOK || !taskIdentifier.MatchString(task.ID) ||
			!model.ValidTerminalContainer(task.Target.ID) || !model.ValidTerminalSize(task.Rows, task.Cols) ||
			len(task.Shell.Paths()) == 0 {
			continue
		}
		sessions.Add(1)
		go func() {
			defer sessions.Done()
			a.serveTerminal(ctx, task, client, openTerminal)
		}()
	}
}

func terminalStreamClient(client *http.Client) *http.Client {
	transport := client.Transport.(*http.Transport).Clone()
	// The WebSocket upgrade uses HTTP/1.1 even when polling negotiates HTTP/2.
	transport.Protocols = new(http.Protocols)
	transport.Protocols.SetHTTP1(true)
	stream := *client
	stream.Transport = transport
	stream.Timeout = 0
	return &stream
}

func (a *agent) serveTerminal(
	ctx context.Context, task model.TerminalRequest, client *http.Client,
	openTerminal func(context.Context, model.TerminalRequest) (*dockerTerminal, string),
) {
	handshake, cancel := context.WithTimeout(ctx, terminalIOTimeout)
	endpoint := a.client.base.String() + agentAPI + "/terminal/" + task.ID + "/stream"
	conn, _, err := websocket.Dial(handshake, endpoint, &websocket.DialOptions{HTTPClient: client})
	cancel()
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(model.TerminalFrameLimit)
	waiting, cancel := context.WithTimeout(ctx, 15*time.Second)
	kind, data, err := conn.Read(waiting)
	cancel()
	var start model.TerminalControl
	if err != nil || kind != websocket.MessageText || json.Unmarshal(data, &start) != nil || start.Type != "start" {
		return
	}
	lease, reason := a.reserveTerminal(ctx, task)
	if lease == nil {
		_ = sendTerminalControl(ctx, conn, model.TerminalControl{Type: "exit", Reason: reason})
		return
	}
	defer a.terminals.release(task.ID, lease)

	var current atomic.Pointer[dockerTerminal]
	var streamWorkers sync.WaitGroup
	streamWorkers.Add(2)
	go func() {
		defer streamWorkers.Done()
		defer lease.cancel()
		readTerminalInput(lease.ctx, conn, &current)
	}()
	go func() {
		defer streamWorkers.Done()
		defer lease.cancel()
		pingTerminal(lease.ctx, conn)
	}()
	defer func() {
		lease.cancel()
		streamWorkers.Wait()
	}()

	tty, reason := openTerminal(lease.ctx, task)
	if tty == nil {
		_ = sendTerminalControl(lease.ctx, conn, model.TerminalControl{Type: "exit", Reason: reason})
		return
	}
	defer func() {
		lease.cancel()
		tty.Close()
	}()
	current.Store(tty)
	if err := sendTerminalControl(lease.ctx, conn, model.TerminalControl{Type: "ready", ShellPath: tty.shellPath}); err != nil {
		return
	}

	output := make([]byte, 16<<10)
	for {
		n, err := tty.Read(output)
		if n > 0 {
			write, cancel := context.WithTimeout(lease.ctx, terminalIOTimeout)
			writeErr := conn.Write(write, websocket.MessageBinary, output[:n])
			cancel()
			if writeErr != nil {
				return
			}
		}
		if err != nil {
			if lease.ctx.Err() == nil {
				reason, code := tty.Result()
				_ = sendTerminalControl(lease.ctx, conn, model.TerminalControl{Type: "exit", Reason: reason, ExitCode: code})
			}
			return
		}
	}
}

func sendTerminalControl(ctx context.Context, conn *websocket.Conn, control model.TerminalControl) error {
	ctx, cancel := context.WithTimeout(ctx, terminalIOTimeout)
	defer cancel()
	return wsjson.Write(ctx, conn, control)
}

func readTerminalInput(ctx context.Context, conn *websocket.Conn, current *atomic.Pointer[dockerTerminal]) {
	for {
		kind, data, err := conn.Read(ctx)
		tty := current.Load()
		if err != nil || tty == nil {
			return
		}
		if kind == websocket.MessageBinary {
			if _, err := tty.Write(data); err != nil {
				return
			}
			continue
		}
		var control model.TerminalControl
		if json.Unmarshal(data, &control) != nil || control.Type != "resize" ||
			!model.ValidTerminalSize(control.Rows, control.Cols) {
			return
		}
		resize, cancel := context.WithTimeout(ctx, terminalIOTimeout)
		err = tty.Resize(resize, control.Rows, control.Cols)
		cancel()
		if err != nil {
			return
		}
	}
}

func pingTerminal(ctx context.Context, conn *websocket.Conn) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ping, cancel := context.WithTimeout(ctx, terminalIOTimeout)
			err := conn.Ping(ping)
			cancel()
			if err != nil {
				return
			}
		}
	}
}
