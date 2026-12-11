package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"duckyard/internal/model"
)

const terminalGuard = `printf '%s\n' "$$"
IFS= read -r unused`

const terminalInteractive = "ducky-terminal-interactive"

// Open the guard's stdin as a second reader. Docker closes non-TTY stdin on
// disconnect even when it keeps TTY stdin open. Neither reader retains a
// writer. The pinned proc directory and nonce identify the original guard.
// Docker gives the TTY its own session and process group. Verify that before
// the watcher signals its own group, so it cannot signal the application.
const terminalShell = `shell=$3
exec 4<"/proc/$1" || exit 125
{ IFS= read -r header && IFS= read -r marker; } < /proc/self/fd/4/cmdline || exit 125
[ "$marker" = "#$2" ] || exit 125
exec 3</proc/self/fd/4/fd/0 || exit 125
exec 4<&-
IFS= read -r stat </proc/self/stat || exit 125
set -- ${stat##*) }
[ "$3" = "$$" ] && [ "$4" = "$$" ] || exit 125
(IFS= read -r unused <&3; kill -KILL 0) &
exec 3<&-
case "$shell" in
	*/bash)
		PROMPT_COMMAND='unset PROMPT_COMMAND; printf "%s\n" "` + terminalInteractive + `"' exec "$shell" --noprofile --norc -i
		;;
	*)
		exec 5<<'DUCKYARD_START'
exec 5<&-
unset ENV
printf '%s\n' '` + terminalInteractive + `'
DUCKYARD_START
		ENV=/proc/self/fd/5 exec "$shell" -i
		;;
esac`

var errTerminalShellUnavailable = errors.New("terminal shell cannot execute")

type dockerTerminal struct {
	client    *http.Client
	target    model.TerminalRequest
	cancel    context.CancelFunc
	shellPath string
	guardID   string
	ttyID     string
	guard     io.ReadWriteCloser
	tty       io.ReadWriteCloser
	output    *bufio.Reader
	stop      sync.Once
	stopped   bool
}

func (d docker) openTerminal(ctx context.Context, task model.TerminalRequest) (_ *dockerTerminal, reason string) {
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", d.socket)
		},
	}
	run, cancel := context.WithCancel(ctx)
	client := &http.Client{Transport: transport}
	defer func() {
		if reason != "" {
			cancel()
		}
	}()
	setup := time.AfterFunc(8*time.Second, cancel)
	defer setup.Stop()
	target := dockerTerminal{client: client, target: task}
	if reason := target.checkTarget(run); reason != "" {
		return nil, reason
	}
	for _, path := range task.Shell.Paths() {
		if run.Err() != nil {
			return nil, "setup_failed"
		}
		t := &dockerTerminal{client: client, target: task, shellPath: path}
		if t.shellMissing(run) {
			continue
		}
		attempt, cancelAttempt := context.WithCancel(run)
		t.cancel = cancelAttempt
		err := t.start(attempt)
		if err == nil && setup.Stop() && run.Err() == nil {
			t.cancel = cancel
			return t, ""
		}
		stopped := t.Close()
		if run.Err() != nil {
			return nil, "setup_failed"
		}
		if reason := target.checkTarget(run); reason != "" {
			return nil, reason
		}
		if !stopped || !errors.Is(err, errTerminalShellUnavailable) {
			return nil, "setup_failed"
		}
	}
	if reason := target.checkTarget(run); reason != "" {
		return nil, reason
	}
	if task.Shell == model.TerminalShellAuto {
		return nil, "no_shell"
	}
	return nil, "shell_unavailable"
}

func (t *dockerTerminal) start(ctx context.Context) error {
	guardCmd := []string{t.shellPath, "-c", ":\n#" + t.target.ID + "\n" + terminalGuard}
	var err error
	t.guardID, err = t.create(ctx, guardCmd, false)
	if err != nil {
		return err
	}
	t.guard, err = t.attach(ctx, t.guardID, false)
	if err != nil {
		return err
	}
	guard, err := guardPID(t.guard, t.shellPath)
	if err != nil {
		return err
	}
	t.ttyID, err = t.create(ctx, []string{t.shellPath, "-c", terminalShell, "duckyard-terminal", guard, t.target.ID, t.shellPath}, true)
	if err != nil {
		return err
	}
	t.tty, err = t.attach(ctx, t.ttyID, true)
	if err != nil {
		return err
	}
	t.output = bufio.NewReaderSize(t.tty, 4096)
	// The marker comes from the interactive shell after exec, not the wrapper.
	// Startup diagnostics before it, such as an unusable locale, are dropped.
	for skipped := 0; ; {
		line, err := t.output.ReadSlice('\n')
		if err != nil {
			return err
		}
		if shellExecRejected(string(line), t.shellPath) {
			return errTerminalShellUnavailable
		}
		if string(bytes.TrimSpace(line)) == terminalInteractive {
			return nil
		}
		if skipped += len(line); skipped > terminalStartupOutputLimit {
			return errors.New("invalid terminal readiness response")
		}
	}
}

func (t *dockerTerminal) request(ctx context.Context, method, path string, input any) (*http.Response, error) {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, body)
	if err != nil {
		return nil, err
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if strings.HasSuffix(path, "/start") {
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "tcp")
	}
	return t.client.Do(req)
}

func (t *dockerTerminal) checkTarget(ctx context.Context) string {
	resp, err := t.request(ctx, http.MethodGet, "/containers/"+t.target.Target.ID+"/json", nil)
	if err != nil {
		if ctx.Err() != nil {
			return "setup_failed"
		}
		return "docker_unavailable"
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "container_replaced"
	}
	var result struct {
		ID     string `json:"Id"`
		Config struct{ Labels map[string]string }
		State  struct{ Status string }
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&result) != nil {
		if ctx.Err() != nil {
			return "setup_failed"
		}
		return "docker_unavailable"
	}
	labels := result.Config.Labels
	if result.ID != t.target.Target.ID || labels["com.docker.compose.project"] != t.target.Deployment.ComposeProject ||
		labels["com.docker.compose.service"] != t.target.Target.Service || !strings.EqualFold(labels[composeOneOffLabel], "false") {
		return "container_replaced"
	}
	if result.State.Status != "running" {
		return "container_stopped"
	}
	return ""
}

func (t *dockerTerminal) shellMissing(ctx context.Context) bool {
	resp, err := t.request(ctx, http.MethodHead, "/containers/"+t.target.Target.ID+"/archive?path="+url.QueryEscape(t.shellPath), nil)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusNotFound
}

func (t *dockerTerminal) create(ctx context.Context, cmd []string, tty bool) (string, error) {
	input := struct {
		AttachStdin  bool
		AttachStdout bool
		AttachStderr bool
		Tty          bool
		Cmd          []string
		Env          []string `json:",omitempty"`
		ConsoleSize  []int    `json:",omitempty"`
	}{
		AttachStdin: true, AttachStdout: true, AttachStderr: true, Tty: tty, Cmd: cmd,
		// Startup hooks and options can write into the handshake, change the
		// watcher's process group or re-enable the image's history file.
		Env: []string{"BASH_ENV=", "ENV=", "HISTFILE=", "PROMPT_COMMAND=", "SHELLOPTS="},
	}
	if tty {
		input.Env = append(input.Env, "TERM=xterm-256color")
		input.ConsoleSize = []int{t.target.Rows, t.target.Cols}
	}
	resp, err := t.request(ctx, http.MethodPost, "/containers/"+t.target.Target.ID+"/exec", input)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var result struct{ ID string }
	if resp.StatusCode != http.StatusCreated || json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&result) != nil ||
		!model.ValidTerminalContainer(result.ID) {
		return "", errors.New("Docker exec creation failed")
	}
	return result.ID, nil
}

func (t *dockerTerminal) attach(ctx context.Context, id string, tty bool) (io.ReadWriteCloser, error) {
	input := struct {
		Tty         bool
		ConsoleSize []int `json:",omitempty"`
	}{Tty: tty}
	if tty {
		input.ConsoleSize = []int{t.target.Rows, t.target.Cols}
	}
	resp, err := t.request(ctx, http.MethodPost, "/exec/"+id+"/start", input)
	if err != nil {
		return nil, err
	}
	stream, ok := resp.Body.(io.ReadWriteCloser)
	if resp.StatusCode != http.StatusSwitchingProtocols || !ok {
		resp.Body.Close()
		return nil, errors.New("Docker exec attachment failed")
	}
	context.AfterFunc(ctx, func() { _ = stream.Close() })
	return stream, nil
}

// terminalStartupOutputLimit bounds the shell startup diagnostics skipped
// before the guard PID and before the readiness marker.
const terminalStartupOutputLimit = 4096

func guardPID(stream io.Reader, path string) (string, error) {
	// Docker multiplexes stdout and stderr for non-TTY attachments. The shell
	// may write startup diagnostics to stderr before the guard prints its PID.
	var header [8]byte
	for skipped := 0; ; {
		if _, err := io.ReadFull(stream, header[:]); err != nil {
			return "", err
		}
		size := binary.BigEndian.Uint32(header[4:])
		if (header[0] != 1 && header[0] != 2) || size == 0 || size > 4096 {
			return "", errors.New("invalid terminal guard response")
		}
		payload := make([]byte, size)
		if _, err := io.ReadFull(stream, payload); err != nil {
			return "", err
		}
		value := strings.TrimSpace(string(payload))
		if shellExecRejected(value, path) {
			return "", errTerminalShellUnavailable
		}
		if header[0] == 1 {
			pid, err := strconv.ParseUint(value, 10, 31)
			if err != nil || pid < 2 || value != strconv.FormatUint(pid, 10) {
				return "", errors.New("invalid terminal guard PID")
			}
			return value, nil
		}
		if skipped += int(size); skipped > terminalStartupOutputLimit {
			return "", errors.New("invalid terminal guard response")
		}
	}
}

func shellExecRejected(message, path string) bool {
	// The upgraded connection can carry a Docker OCI error or a bare exec
	// diagnostic from the runtime. Exit status alone can include attach errors.
	detail := strings.TrimSpace(message)
	if strings.HasPrefix(detail, "OCI runtime exec failed: ") {
		_, wrapped, ok := strings.Cut(detail, "unable to start container process: ")
		if !ok {
			return false
		}
		detail = wrapped
	}
	for _, prefix := range []string{"exec: " + strconv.Quote(path) + ": stat " + path + ": ", "exec: " + strconv.Quote(path) + ": ", "exec " + path + ": "} {
		if cause, ok := strings.CutPrefix(detail, prefix); ok {
			cause, _, _ = strings.Cut(cause, ":")
			switch cause {
			case "no such file or directory", "permission denied", "exec format error", "is a directory", "not a directory", "too many levels of symbolic links":
				return true
			}
		}
	}
	return false
}

func (t *dockerTerminal) Read(p []byte) (int, error)  { return t.output.Read(p) }
func (t *dockerTerminal) Write(p []byte) (int, error) { return t.tty.Write(p) }

func (t *dockerTerminal) Resize(ctx context.Context, rows, cols int) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	resp, err := t.request(ctx, http.MethodPost, fmt.Sprintf("/exec/%s/resize?h=%d&w=%d", t.ttyID, rows, cols), nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("Docker exec resize failed")
	}
	return nil
}

type ttyExecState struct {
	Running  bool
	ExitCode *int
}

func (t *dockerTerminal) execState(ctx context.Context, id string) (ttyExecState, bool) {
	var state ttyExecState
	resp, err := t.request(ctx, http.MethodGet, "/exec/"+id+"/json", nil)
	if err != nil {
		return state, false
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return state, true
	}
	ok := resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&state) == nil
	return state, ok
}

func (t *dockerTerminal) Result() (string, *int) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for {
		state, ok := t.execState(ctx, t.ttyID)
		if reason := t.checkTarget(ctx); reason != "" {
			return reason, nil
		}
		if ok && !state.Running && state.ExitCode != nil {
			return "exited", state.ExitCode
		}
		if !wait(ctx, 50*time.Millisecond) {
			return "setup_failed", nil
		}
	}
}

func (t *dockerTerminal) Close() bool {
	t.stop.Do(func() {
		if t.guard != nil {
			t.guard.Close()
		}
		t.cancel()
		if t.tty != nil {
			t.tty.Close()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		for _, id := range []string{t.ttyID, t.guardID} {
			if id == "" {
				continue
			}
			for {
				state, ok := t.execState(ctx, id)
				if ok && !state.Running {
					break
				}
				if !wait(ctx, 50*time.Millisecond) {
					return
				}
			}
		}
		t.stopped = true
	})
	return t.stopped
}
