package agent

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"duckyard/internal/model"
)

func TestDockerTerminalShellSelection(t *testing.T) {
	const invalidExec = "OCI runtime exec failed: exec failed: unable to start container process: exec: \"/bin/sh\": permission denied\r\n"
	const badFormat = "exec /bin/sh: exec format error\r\n"
	shAndBash := []string{"/bin/sh", "/bin/bash"}
	const localeWarning = "bash: warning: setlocale: LC_ALL: cannot change locale (en_US.UTF-8): No such file or directory"
	for _, test := range []struct {
		name          string
		shell         model.TerminalShell
		present       []string
		rejectTTY     string
		guardFail     string
		guardStderr   bool
		guardWarnings []string
		guardStdout   string
		ttyWarning    string
		wantExecs     []string
		wantPath      string
		wantGuard     string
		wantExit      string
	}{
		{
			name: "prefers sh", shell: "auto", present: []string{"/bin/sh", "/usr/bin/bash"},
			wantExecs: []string{"/bin/sh", "/bin/sh"}, wantPath: "/bin/sh",
		}, {
			name: "uses Bash without sh", shell: "auto", present: []string{"/usr/bin/bash"},
			wantExecs: []string{"/usr/bin/bash", "/usr/bin/bash"}, wantPath: "/usr/bin/bash",
		}, {
			name: "prefers second sh path to Bash", shell: "auto", present: []string{"/usr/bin/sh", "/bin/bash"},
			wantExecs: []string{"/usr/bin/sh", "/usr/bin/sh"}, wantPath: "/usr/bin/sh",
		}, {
			name: "asks only for Bash", shell: "bash", present: []string{"/bin/sh", "/usr/bin/bash"},
			wantExecs: []string{"/usr/bin/bash", "/usr/bin/bash"}, wantPath: "/usr/bin/bash",
		}, {
			name: "BusyBox belongs to ash", shell: "ash", present: []string{"/bin/sh", "/busybox/sh"},
			wantExecs: []string{"/busybox/sh", "/busybox/sh"}, wantPath: "/busybox/sh",
		}, {
			name: "fallback on direct exec rejection", shell: "auto", present: shAndBash, rejectTTY: invalidExec,
			wantExecs: []string{"/bin/sh", "/bin/sh", "/bin/bash", "/bin/bash"}, wantPath: "/bin/bash",
		}, {
			name: "fallback on exec format error", shell: "auto", present: shAndBash, guardFail: badFormat, guardStderr: true,
			wantExecs: []string{"/bin/sh", "/bin/bash", "/bin/bash"}, wantPath: "/bin/bash",
		}, {
			name: "selected shell rejected for exec format", shell: "sh", present: shAndBash, guardFail: badFormat, guardStderr: true,
			wantExecs: []string{"/bin/sh"}, wantExit: "shell_unavailable",
		}, {
			name: "does not accept a guard PID from stderr", shell: "auto", present: shAndBash, guardFail: "23\n", guardStderr: true,
			wantExecs: []string{"/bin/sh"}, wantExit: "setup_failed",
		}, {
			name: "takes the guard PID only from stdout", shell: "auto", present: shAndBash, guardWarnings: []string{"23\n"}, guardStdout: "24\n",
			wantExecs: []string{"/bin/sh", "/bin/sh"}, wantPath: "/bin/sh", wantGuard: "24",
		}, {
			name: "skips shell startup warnings", shell: "bash", present: []string{"/bin/sh", "/usr/bin/bash"},
			guardWarnings: []string{"bash: warning: ", localeWarning[len("bash: warning: "):], "\n"},
			ttyWarning:    localeWarning + "\r\n" + localeWarning + "\r\n",
			wantExecs:     []string{"/usr/bin/bash", "/usr/bin/bash"}, wantPath: "/usr/bin/bash", wantGuard: "23",
		}, {
			name: "limits diagnostics before the guard PID", shell: "bash", present: []string{"/usr/bin/bash"},
			guardWarnings: slices.Repeat([]string{strings.Repeat("w", 1000)}, 5),
			wantExecs:     []string{"/usr/bin/bash"}, wantExit: "setup_failed",
		}, {
			name: "limits diagnostics before readiness", shell: "bash", present: []string{"/usr/bin/bash"},
			ttyWarning: strings.Repeat(strings.Repeat("w", 99)+"\n", 42),
			wantExecs:  []string{"/usr/bin/bash", "/usr/bin/bash"}, wantExit: "setup_failed",
		}, {
			name: "stops on wrapper failure", shell: "auto", present: shAndBash, rejectTTY: "wrapper failed\n",
			wantExecs: []string{"/bin/sh", "/bin/sh"}, wantExit: "setup_failed",
		}, {
			name: "requires interactive readiness", shell: "auto", present: shAndBash, rejectTTY: "ducky-terminal-ready\r\n",
			wantExecs: []string{"/bin/sh", "/bin/sh"}, wantExit: "setup_failed",
		}, {
			name: "stops on generic exec failure", shell: "auto", present: shAndBash,
			guardFail: "OCI runtime exec failed: unable to start container process: chdir to cwd: permission denied\r\n",
			wantExecs: []string{"/bin/sh"}, wantExit: "setup_failed",
		}, {
			name: "no candidate", shell: "auto", wantExit: "no_shell",
		}, {
			name: "manual shell unavailable", shell: "ash", present: []string{"/bin/sh"}, wantExit: "shell_unavailable",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			task := model.TerminalRequest{
				ID: "term_test", Shell: test.shell, Rows: 24, Cols: 80,
				Deployment: model.Deployment{ComposeProject: "test"},
				Target:     model.TerminalTarget{ID: strings.Repeat("a", 64), Service: "web"},
			}
			container := "/containers/" + task.Target.ID
			var mu sync.Mutex
			var cmds []string
			var guards []string
			var candidates []string
			running := make(map[string]bool)
			inspected := make(map[string]bool)
			socket := openTerminalTestSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch r.URL.Path {
				case container + "/json":
					fmt.Fprintf(w, `{"Id":%q,"Config":{"Labels":{"com.docker.compose.project":"test","com.docker.compose.service":"web","com.docker.compose.oneoff":"False"}},"State":{"Status":"running"}}`, task.Target.ID)
				case container + "/archive":
					path := r.URL.Query().Get("path")
					candidates = append(candidates, path)
					if !slices.Contains(test.present, path) {
						w.WriteHeader(http.StatusNotFound)
					}
				case container + "/exec":
					var input struct {
						Cmd []string
						Env []string
						Tty bool
					}
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					for _, env := range []string{"HISTFILE=", "ENV=", "BASH_ENV=", "PROMPT_COMMAND=", "SHELLOPTS="} {
						if !slices.Contains(input.Env, env) {
							t.Errorf("exec %v is missing %s", input.Cmd, env)
						}
					}
					if input.Tty && input.Cmd[len(input.Cmd)-1] != input.Cmd[0] {
						t.Errorf("wrapper does not launch its own shell path: %v", input.Cmd)
					}
					if input.Tty {
						guards = append(guards, input.Cmd[4])
					}
					if test.rejectTTY == invalidExec && input.Cmd[0] == "/bin/bash" {
						for _, id := range []string{fmt.Sprintf("%064x", 1), fmt.Sprintf("%064x", 2)} {
							if running[id] || !inspected[id] {
								t.Errorf("fallback started before exec %s was confirmed stopped", id)
							}
						}
					}
					cmds = append(cmds, input.Cmd[0])
					w.WriteHeader(http.StatusCreated)
					fmt.Fprintf(w, `{"Id":"%064x"}`, len(cmds))
				default:
					parts := strings.Split(r.URL.Path, "/")
					if len(parts) != 4 || parts[1] != "exec" {
						t.Errorf("unexpected request: %s", r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
						return
					}
					id := parts[2]
					switch parts[3] {
					case "start":
						var input struct{ Tty bool }
						if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
							t.Error(err)
							return
						}
						conn, stream, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						fmt.Fprint(stream, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
						keepOpen := false
						frame := func(kind byte, payload string) {
							header := [8]byte{kind}
							binary.BigEndian.PutUint32(header[4:], uint32(len(payload)))
							stream.Write(header[:])
							stream.WriteString(payload)
						}
						if input.Tty {
							if cmds[len(cmds)-1] == "/bin/sh" && test.rejectTTY != "" {
								fmt.Fprint(stream, test.rejectTTY)
							} else {
								fmt.Fprint(stream, test.ttyWarning+terminalInteractive+"\r\n$ ")
								keepOpen = true
							}
						} else if cmds[len(cmds)-1] == "/bin/sh" && test.guardFail != "" {
							kind := byte(1)
							if test.guardStderr {
								kind = 2
							}
							frame(kind, test.guardFail)
						} else {
							for _, warning := range test.guardWarnings {
								frame(2, warning)
							}
							frame(1, cmp.Or(test.guardStdout, "23\n"))
							keepOpen = true
						}
						if err := stream.Flush(); err != nil {
							t.Error(err)
						}
						if keepOpen {
							running[id] = true
							go func() {
								defer conn.Close()
								_, _ = io.Copy(io.Discard, stream)
								mu.Lock()
								defer mu.Unlock()
								running[id] = false
							}()
						} else {
							conn.Close()
						}
					case "json":
						inspected[id] = true
						fmt.Fprintf(w, `{"Running":%t,"ExitCode":126}`, running[id])
					default:
						t.Errorf("unexpected exec request: %s", r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
				}
			}))

			tty, reason := (docker{socket: socket}).openTerminal(t.Context(), task)
			if tty != nil {
				defer tty.Close()
			}
			if reason != test.wantExit || (tty != nil) != (test.wantPath != "") {
				t.Fatalf("terminal opened = %t, reason = %q, want path %q or reason %q", tty != nil, reason, test.wantPath, test.wantExit)
			}
			if tty != nil {
				if tty.shellPath != test.wantPath {
					t.Errorf("opened %q, want %q", tty.shellPath, test.wantPath)
				}
				prompt := make([]byte, 2)
				if _, err := io.ReadFull(tty, prompt); err != nil || string(prompt) != "$ " {
					t.Errorf("prompt = %q, err = %v", prompt, err)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(cmds, test.wantExecs) {
				t.Errorf("exec paths = %v, want %v", cmds, test.wantExecs)
			}
			if test.wantGuard != "" && (len(guards) == 0 || guards[len(guards)-1] != test.wantGuard) {
				t.Errorf("wrapper guard PIDs = %v, want %s", guards, test.wantGuard)
			}
			if test.wantExit == "no_shell" {
				want := []string{"/bin/sh", "/usr/bin/sh", "/bin/bash", "/usr/bin/bash", "/bin/ash", "/busybox/sh"}
				if !slices.Equal(candidates, want) {
					t.Errorf("Auto attempted %v, want %v", candidates, want)
				}
			}
		})
	}
}

func TestDockerTerminalReportsUnavailableEngine(t *testing.T) {
	task := model.TerminalRequest{Shell: model.TerminalShellAuto}
	tty, reason := (docker{socket: filepath.Join(t.TempDir(), "missing.sock")}).openTerminal(t.Context(), task)
	if tty != nil || reason != "docker_unavailable" {
		t.Fatalf("terminal opened = %t, reason = %q", tty != nil, reason)
	}
}

func openTerminalTestSocket(t *testing.T, handler http.Handler) string {
	t.Helper()
	// Keep the socket path below the Unix address limit on macOS and Linux.
	dir, err := os.MkdirTemp("/tmp", "dy-term-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(dir) })
	path := filepath.Join(dir, "docker.sock")
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	return path
}
