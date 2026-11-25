package server

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"time"

	"duckyard/internal/model"

	"github.com/coder/websocket"
)

const (
	terminalPollTime       = 3 * time.Second
	terminalAttachmentTime = 15 * time.Second
	terminalWriteTime      = 3 * time.Second
)

type terminalReason string

func (r terminalReason) Error() string { return string(r) }

type terminalTargets struct {
	Generation int64                  `json:"generation"`
	Status     string                 `json:"status"`
	Targets    []model.TerminalTarget `json:"targets"`
	deployment model.Deployment
}

func (s *Server) terminalTargets(r *http.Request) (terminalTargets, error) {
	view := terminalTargets{Targets: []model.TerminalTarget{}}
	d := &view.deployment
	d.InstanceID = r.PathValue("id")
	var hostBody, reportBody []byte
	var retired, active bool
	err := s.store.db.QueryRowContext(r.Context(), `SELECT d.id,d.host_id,d.project,d.generation,i.retired,
		EXISTS(SELECT 1 FROM operations o WHERE o.instance_id=i.id AND o.status IN ('queued','running')),
		h.body, reports.body FROM instances i JOIN deployments d ON d.instance_id=i.id
		JOIN hosts h ON h.id=d.host_id LEFT JOIN reports ON reports.deployment_id=d.id WHERE i.id=?`,
		d.InstanceID).Scan(&d.ID, &d.HostID, &d.ComposeProject, &d.Generation, &retired, &active, &hostBody, &reportBody)
	if err != nil {
		return view, err
	}
	var host model.Host
	if err := decode(hostBody, &host); err != nil {
		return view, err
	}
	view.Generation = d.Generation
	switch {
	case s.hostView(host).ConnectionStatus != "online":
		view.Status = "host_offline"
	case !host.TerminalSupported:
		view.Status = "agent_unsupported"
	case host.RuntimeStatus != "ready":
		view.Status = "runtime_unavailable"
	case active:
		view.Status = "operation_in_progress"
	default:
		view.Status = "no_running_containers"
		if !retired && len(reportBody) != 0 {
			var report model.InstanceReport
			if err := decode(reportBody, &report); err != nil {
				return view, err
			}
			if report.Generation == d.Generation && len(report.TerminalTargets) != 0 {
				view.Status = "ready"
				view.Targets = report.TerminalTargets
			}
		}
	}
	return view, nil
}

func (s *Server) getTerminalTargets(w http.ResponseWriter, r *http.Request) error {
	view, err := s.terminalTargets(r)
	if err != nil {
		return err
	}
	reply(w, http.StatusOK, view)
	return nil
}

func terminalAvailability(status string) error {
	switch status {
	case "ready":
		return nil
	case "host_offline":
		return issue(409, "HOST_OFFLINE", "Wait for the Host to reconnect.")
	case "agent_unsupported":
		return issue(409, "TERMINAL_UNSUPPORTED", "The Host's Agent does not support terminals.")
	case "runtime_unavailable":
		return issue(409, "RUNTIME_UNAVAILABLE", "Docker is unavailable on the Host.")
	case "operation_in_progress":
		return issue(409, "OPERATION_IN_PROGRESS", "Wait for the current instance operation to finish.")
	default:
		return issue(409, "NO_RUNNING_CONTAINERS", "The instance has no running containers.")
	}
}

func (s *Server) createTerminal(w http.ResponseWriter, r *http.Request) error {
	if !sameOrigin(r) {
		return issue(403, "CROSS_ORIGIN", "Open Duckyard directly to make changes.")
	}
	login := s.cookieLogin(r)
	if login == nil {
		return issue(401, "AUTH_REQUIRED", "Sign in as the administrator.")
	}
	var body struct {
		Generation  int64           `json:"generation"`
		ContainerID string          `json:"containerId"`
		Rows        int             `json:"rows"`
		Cols        int             `json:"cols"`
		Shell       json.RawMessage `json:"shell"`
	}
	if err := readJSON(w, r, &body, 16384); err != nil {
		return err
	}
	if body.Generation < 1 || !model.ValidTerminalContainer(body.ContainerID) || !model.ValidTerminalSize(body.Rows, body.Cols) {
		return issue(422, "INVALID_TERMINAL_REQUEST", "Choose a container and provide valid terminal dimensions.")
	}
	shell := model.TerminalShellAuto
	if body.Shell != nil {
		var requested model.TerminalShell
		if json.Unmarshal(body.Shell, &requested) != nil || len(requested.Paths()) == 0 {
			return issue(422, "INVALID_TERMINAL_REQUEST", "Choose Auto, sh, bash, or ash.")
		}
		shell = requested
	}
	request, err := s.registerTerminal(r, login, body.Generation, body.ContainerID, shell, body.Rows, body.Cols)
	if err != nil {
		return err
	}
	reply(w, http.StatusCreated, map[string]string{"id": request.ID})
	return nil
}

func (s *Server) registerTerminal(r *http.Request, login context.Context, generation int64, containerID string, shell model.TerminalShell, rows, cols int) (model.TerminalRequest, error) {
	b := &s.terminals
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return model.TerminalRequest{}, issue(503, "TERMINAL_UNAVAILABLE", "The Server is shutting down.")
	}
	view, err := s.terminalTargets(r)
	if err != nil {
		return model.TerminalRequest{}, err
	}
	replaced := issue(409, "CONTAINER_REPLACED", "Refresh the container list and choose the target again.")
	if view.Generation != generation {
		return model.TerminalRequest{}, replaced
	}
	if err := terminalAvailability(view.Status); err != nil {
		return model.TerminalRequest{}, err
	}
	index := slices.IndexFunc(view.Targets, func(t model.TerminalTarget) bool { return t.ID == containerID })
	if index < 0 {
		return model.TerminalRequest{}, replaced
	}
	if login.Err() != nil {
		return model.TerminalRequest{}, issue(401, "AUTH_REQUIRED", "Sign in as the administrator.")
	}
	request := model.TerminalRequest{
		ID: randomID("term_"), Deployment: view.deployment, Target: view.Targets[index], Shell: shell, Rows: rows, Cols: cols,
	}
	ctx, cancel := context.WithCancelCause(login)
	session := &terminalSession{
		request: request, login: login, ctx: ctx, cancel: cancel,
		attachments: make(chan terminalAttachment), frames: make(chan terminalFrame), finished: make(chan struct{}),
	}
	b.sessions[request.ID] = session
	b.active.Add(1)
	go b.relay(session)
	return request, nil
}

type terminalBroker struct {
	mu       sync.Mutex
	sessions map[string]*terminalSession
	wake     chan struct{}
	closed   bool
	active   sync.WaitGroup
}

func newTerminalBroker() terminalBroker {
	return terminalBroker{sessions: make(map[string]*terminalSession), wake: make(chan struct{})}
}

func (b *terminalBroker) close() {
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		close(b.wake)
		for _, t := range b.sessions {
			t.cancel(terminalReason("server_closed"))
		}
	}
	b.mu.Unlock()
	b.active.Wait()
}

type terminalSession struct {
	request     model.TerminalRequest
	login       context.Context
	ctx         context.Context
	cancel      context.CancelCauseFunc
	attachments chan terminalAttachment
	frames      chan terminalFrame
	finished    chan struct{}

	// Attachment and claim state is protected by terminalBroker.mu.
	browserReserved  bool
	browserConnected bool
	claimed          bool
	agentReserved    bool
}

type terminalAttachment struct {
	browser bool
	conn    *websocket.Conn
}

type terminalFrame struct {
	browser bool
	kind    websocket.MessageType
	data    []byte
	closed  bool
}

func (s *Server) nextTerminal(w http.ResponseWriter, r *http.Request, hostID string) error {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		return issue(405, "METHOD_NOT_ALLOWED", "Use GET to claim a terminal.")
	}
	deadline := time.NewTimer(terminalPollTime)
	defer deadline.Stop()
	b := &s.terminals
	for {
		b.mu.Lock()
		for _, t := range b.sessions {
			if t.request.Deployment.HostID == hostID && t.ctx.Err() == nil && t.browserConnected && !t.claimed {
				t.claimed = true
				b.mu.Unlock()
				reply(w, http.StatusOK, t.request)
				return nil
			}
		}
		wake, closed := b.wake, b.closed
		b.mu.Unlock()
		if closed {
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		select {
		case <-r.Context().Done():
			return r.Context().Err()
		case <-deadline.C:
			w.WriteHeader(http.StatusNoContent)
			return nil
		case <-wake:
		}
	}
}

func (s *Server) browserTerminal(w http.ResponseWriter, r *http.Request) error {
	origins := r.Header.Values("Origin")
	if r.TLS == nil || len(origins) != 1 || origins[0] != "https://"+r.Host {
		return issue(403, "CROSS_ORIGIN", "Open Duckyard directly to connect to the terminal.")
	}
	login := s.cookieLogin(r)
	if login == nil {
		return issue(401, "AUTH_REQUIRED", "Sign in as the administrator.")
	}
	return s.terminals.attach(w, r, login, "")
}

func (s *Server) agentTerminal(w http.ResponseWriter, r *http.Request, hostID string) error {
	return s.terminals.attach(w, r, nil, hostID)
}

func (b *terminalBroker) attach(w http.ResponseWriter, r *http.Request, login context.Context, hostID string) error {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		return issue(405, "METHOD_NOT_ALLOWED", "Use GET to connect to a terminal.")
	}
	browser := login != nil
	b.mu.Lock()
	t := b.sessions[r.PathValue("session")]
	if t == nil || t.ctx.Err() != nil || (browser && (t.login != login || t.request.Deployment.InstanceID != r.PathValue("id"))) ||
		(!browser && (t.request.Deployment.HostID != hostID || !t.claimed)) {
		b.mu.Unlock()
		return issue(404, "TERMINAL_NOT_FOUND", "The terminal session is unavailable.")
	}
	reserved := &t.agentReserved
	if browser {
		reserved = &t.browserReserved
	}
	if *reserved {
		b.mu.Unlock()
		return issue(409, "TERMINAL_ALREADY_ATTACHED", "This terminal connection has already been opened.")
	}
	*reserved = true
	b.mu.Unlock()

	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		b.mu.Lock()
		*reserved = false
		b.mu.Unlock()
		return nil // Accept writes the handshake failure.
	}
	conn.SetReadLimit(model.TerminalFrameLimit)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopServer := context.AfterFunc(r.Context(), func() { t.cancel(terminalReason("server_closed")) })
	defer stopServer()
	if !browser {
		defer conn.CloseNow()
		// Close the Agent immediately even if the Browser stops reading.
		stop := context.AfterFunc(t.ctx, func() { _ = conn.CloseNow() })
		defer stop()
	}
	select {
	case t.attachments <- terminalAttachment{browser: browser, conn: conn}:
	case <-t.ctx.Done():
		_ = conn.CloseNow()
		return nil
	}
	if browser {
		b.mu.Lock()
		if !b.closed && t.ctx.Err() == nil {
			t.browserConnected = true
			close(b.wake)
			b.wake = make(chan struct{})
		}
		b.mu.Unlock()
	}
	go pingTerminal(ctx, conn)
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil && browser {
			t.cancel(terminalReason("browser_disconnected"))
			return nil
		}
		select {
		case t.frames <- terminalFrame{browser: browser, kind: kind, data: data, closed: err != nil}:
		case <-t.ctx.Done():
			if browser {
				// The relay owns the browser connection and writes its final control frame.
				<-t.finished
			}
			return nil
		}
		if err != nil {
			return nil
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
			ping, cancel := context.WithTimeout(ctx, terminalWriteTime)
			err := conn.Ping(ping)
			cancel()
			if err != nil {
				_ = conn.CloseNow()
				return
			}
		}
	}
}

func (b *terminalBroker) relay(t *terminalSession) {
	defer b.active.Done()
	defer close(t.finished)
	defer func() {
		b.mu.Lock()
		delete(b.sessions, t.request.ID)
		b.mu.Unlock()
	}()
	relay := terminalRelay{}
	exit := relay.run(t)
	t.cancel(terminalReason(exit.Reason))
	if relay.agent != nil {
		_ = relay.agent.CloseNow()
	}
	if relay.browser != nil {
		_ = sendTerminal(context.Background(), relay.browser, websocket.MessageText, encode(exit))
		_ = relay.browser.CloseNow()
	}
}

type terminalRelay struct {
	browser *websocket.Conn
	agent   *websocket.Conn
	ready   bool
}

func (s *terminalRelay) run(t *terminalSession) model.TerminalControl {
	deadline := time.NewTimer(terminalAttachmentTime)
	defer deadline.Stop()
	waiting := deadline.C
	for t.ctx.Err() == nil {
		select {
		case <-t.ctx.Done():
		case <-waiting:
			return terminalExit("attachment_timeout")
		case attachment := <-t.attachments:
			if attachment.browser {
				s.browser = attachment.conn
			} else {
				s.agent = attachment.conn
			}
			if s.browser != nil && s.agent != nil {
				waiting = nil
				deadline.Stop()
				if err := sendTerminal(t.ctx, s.agent, websocket.MessageText, encode(model.TerminalControl{Type: "start"})); err != nil {
					t.cancel(terminalReason("agent_disconnected"))
				}
			}
		case frame := <-t.frames:
			if exit := s.forward(t.ctx, frame, t.request.Shell); exit.Type != "" && t.ctx.Err() == nil {
				return exit
			}
		}
	}
	if reason, ok := context.Cause(t.ctx).(terminalReason); ok {
		return terminalExit(string(reason))
	}
	return terminalExit("login_ended")
}

func terminalExit(reason string) model.TerminalControl {
	return model.TerminalControl{Type: "exit", Reason: reason}
}

func (s *terminalRelay) forward(ctx context.Context, frame terminalFrame, shell model.TerminalShell) model.TerminalControl {
	var control model.TerminalControl
	if frame.closed {
		return terminalExit("agent_disconnected")
	}
	if frame.kind == websocket.MessageText && json.Unmarshal(frame.data, &control) != nil {
		return terminalExit("invalid_protocol")
	}
	if frame.browser {
		if frame.kind == websocket.MessageText {
			if control.Type != "resize" || !model.ValidTerminalSize(control.Rows, control.Cols) {
				return terminalExit("invalid_protocol")
			}
			frame.data = encode(model.TerminalControl{Type: "resize", Rows: control.Rows, Cols: control.Cols})
		}
		if s.ready && sendTerminal(ctx, s.agent, frame.kind, frame.data) != nil {
			return terminalExit("agent_disconnected")
		}
		return model.TerminalControl{}
	}
	switch {
	case frame.kind == websocket.MessageText && control.Type == "exit":
		switch control.Reason {
		case "exited", "container_replaced", "container_stopped", "no_shell", "shell_unavailable", "setup_failed", "docker_unavailable":
			return model.TerminalControl{Type: "exit", Reason: control.Reason, ExitCode: control.ExitCode}
		default:
			return terminalExit("setup_failed")
		}
	case frame.kind == websocket.MessageText && control.Type == "ready" && !s.ready:
		if !slices.Contains(shell.Paths(), control.ShellPath) {
			return terminalExit("invalid_protocol")
		}
		s.ready = true
		frame.data = encode(model.TerminalControl{Type: "ready", ShellPath: control.ShellPath})
	case frame.kind == websocket.MessageBinary && s.ready:
	default:
		return terminalExit("invalid_protocol")
	}
	if sendTerminal(ctx, s.browser, frame.kind, frame.data) != nil {
		return terminalExit("browser_disconnected")
	}
	return model.TerminalControl{}
}

func sendTerminal(ctx context.Context, conn *websocket.Conn, kind websocket.MessageType, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, terminalWriteTime)
	defer cancel()
	return conn.Write(ctx, kind, body)
}
