package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"duckyard/internal/apppackage"
	"duckyard/internal/model"
)

const (
	dockerOutputLimit  = 256 << 10
	maxLogLines        = 200
	composeOneOffLabel = "com.docker.compose.oneoff"
)

type docker struct {
	socket string
	config string
	lock   *os.File
}

type boundedOutput struct {
	buffer    bytes.Buffer
	truncated bool
}

func (o *boundedOutput) Write(p []byte) (int, error) {
	size := min(len(p), dockerOutputLimit-o.buffer.Len())
	o.truncated = o.truncated || size != len(p)
	_, _ = o.buffer.Write(p[:size])
	// Keep draining so diagnostics do not change the process exit status.
	return len(p), nil
}

type logTail struct {
	lines    []timestampedLogLine
	total    int
	partial  []byte
	dropping bool
}

type timestampedLogLine struct {
	at   time.Time
	text []byte
}

func (o *logTail) Write(p []byte) (int, error) {
	size := len(p)
	for len(p) > 0 {
		line, rest, complete := bytes.Cut(p, []byte{'\n'})
		if !o.dropping && len(o.partial)+len(line)+1 <= dockerOutputLimit {
			o.partial = append(o.partial, line...)
			if complete {
				o.addLine()
			}
		} else {
			// Never keep a fragment of a line that may contain a secret.
			o.partial = nil
			o.dropping = !complete
		}
		p = rest
	}
	return size, nil
}

func (o *logTail) addLine() {
	line := timestampedLogLine{text: o.partial}
	o.partial = nil
	if _, message, found := bytes.Cut(line.text, []byte(" | ")); found {
		stamp, _, _ := bytes.Cut(message, []byte{' '})
		if len(stamp) <= len(time.RFC3339Nano) {
			line.at, _ = time.Parse(time.RFC3339Nano, string(stamp))
		}
	}
	// Compose fetches each container's tail concurrently. Keep the latest
	// entries by their log timestamps before applying either output limit.
	index := sort.Search(len(o.lines), func(i int) bool { return o.lines[i].at.After(line.at) })
	size := len(line.text) + 1
	if index == 0 && (len(o.lines) == maxLogLines || o.total+size > dockerOutputLimit) {
		return
	}
	o.lines = slices.Insert(o.lines, index, line)
	o.total += size
	remove := 0
	for len(o.lines)-remove > maxLogLines || o.total > dockerOutputLimit {
		o.total -= len(o.lines[remove].text) + 1
		remove++
	}
	o.lines = slices.Delete(o.lines, 0, remove)
}

func (o *logTail) bytes() []byte {
	if len(o.partial) > 0 {
		o.addLine()
	}
	result := make([]byte, 0, o.total)
	for _, line := range o.lines {
		result = append(result, line.text...)
		result = append(result, '\n')
	}
	return result
}

func (d docker) run(ctx context.Context, dir string, stdout io.Writer, args ...string) error {
	argv := append([]string{"--host", "unix://" + d.socket, "--config", d.config}, args...)
	command := exec.CommandContext(ctx, "docker", argv...)
	command.Dir = dir
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		if err := syscall.Kill(-command.Process.Pid, syscall.SIGKILL); !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return os.ErrProcessDone
	}
	// Keep this state directory locked if the Agent dies while Docker is still executing.
	command.ExtraFiles = []*os.File{d.lock}
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + d.config, "LANG=C", "LC_ALL=C"}
	command.WaitDelay = 2 * time.Second
	var stderr boundedOutput
	command.Stdout, command.Stderr = stdout, &stderr
	err := command.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return dockerError{diagnostic: strings.ToLower(stderr.buffer.String())}
	}
	return nil
}

func (d docker) output(ctx context.Context, dir string, args ...string) ([]byte, error) {
	var stdout boundedOutput
	if err := d.run(ctx, dir, &stdout, args...); err != nil {
		return nil, err
	}
	if stdout.truncated {
		return nil, errors.New("Docker response exceeded the collection limit")
	}
	return stdout.buffer.Bytes(), nil
}

type dockerError struct {
	diagnostic string
}

func (dockerError) Error() string { return "Docker command failed" }

func (d docker) ready(ctx context.Context) (bool, string) {
	version, err := d.output(ctx, d.config, "compose", "version", "--short")
	if err != nil {
		return false, "compose_unavailable"
	}
	major, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(string(version)), "v"), ".")
	if major != "2" && major != "5" {
		return false, "compose_version_unsupported"
	}
	if err := d.run(ctx, d.config, nil, "info", "--format", "{{.ServerVersion}}"); err != nil {
		return false, "docker_unavailable"
	}
	return true, ""
}

func composePath(deploymentDir string, generation int64) string {
	return filepath.Join(deploymentDir, fmt.Sprintf("compose-%d.yaml", generation))
}

func (d docker) compose(ctx context.Context, dir, project string, generation int64, args ...string) ([]byte, error) {
	if err := checkPrivateDirectory(dir); err != nil {
		return nil, err
	}
	path := composePath(dir, generation)
	argv := append([]string{"compose", "--ansi", "never", "--project-directory", dir,
		"--env-file", os.DevNull, "--project-name", project, "--file", path}, args...)
	switch args[0] {
	case "logs":
		var tail logTail
		if err := d.run(ctx, dir, &tail, argv...); err != nil {
			return nil, err
		}
		return tail.bytes(), nil
	case "ps":
		return d.output(ctx, dir, argv...)
	default:
		return nil, d.run(ctx, dir, nil, argv...)
	}
}

type publishedPort struct {
	Number   int    `json:"PublishedPort"`
	Protocol string `json:"Protocol"`
}

// Request complete IDs without collecting the unbounded command and label display fields.
const composeStatusFormat = `{"ID":{{json .ID}},"Name":{{json .Name}},"Service":{{json .Service}},` +
	`"State":{{json .State}},"Health":{{json .Health}},"OneOff":{{json (.Label "` + composeOneOffLabel + `")}},` +
	`"ExitCode":{{json .ExitCode}},"Publishers":{{json .Publishers}}}`

type container struct {
	ID         string          `json:"ID"`
	Name       string          `json:"Name"`
	Service    string          `json:"Service"`
	State      string          `json:"State"`
	Health     string          `json:"Health"`
	OneOff     string          `json:"OneOff"`
	ExitCode   int             `json:"ExitCode"`
	Publishers []publishedPort `json:"Publishers"`
}

type composeRuntime interface {
	ready(ctx context.Context) (bool, string)
	compose(ctx context.Context, dir, project string, generation int64, args ...string) ([]byte, error)
	containers(ctx context.Context, dir, project string, generation int64) ([]container, error)
	removeOneOffs(ctx context.Context, dir, project string) error
	runningContainerStarts(ctx context.Context, dir string, ids []string) map[string]string
	configuredPorts(ctx context.Context, dir, id string) ([]publishedPort, error)
	containerError(ctx context.Context, dir, id string) string
	stats(ctx context.Context, containers []container) model.Resources
}

func (d docker) containers(ctx context.Context, dir, project string, generation int64) ([]container, error) {
	output, err := d.compose(ctx, dir, project, generation, "ps", "--all", "--no-trunc", "--format", composeStatusFormat)
	if err != nil {
		return nil, err
	}
	containers, err := decodeDockerRows[container](output)
	if err != nil {
		return nil, err
	}
	for i := range containers {
		c := &containers[i]
		if c.ExitCode != 0 || (c.State != "restarting" && c.State != "dead") || !model.ValidTerminalContainer(c.ID) {
			continue
		}
		// Compose can omit the previous exit code while the Engine is
		// restarting a container. Inspect only the specific state field.
		output, err := d.output(ctx, dir, "container", "inspect", "--format", "{{json .State.ExitCode}}", c.ID)
		if err == nil {
			var exitCode int
			if json.Unmarshal(output, &exitCode) == nil {
				c.ExitCode = exitCode
			}
		}
	}
	return containers, nil
}

func (d docker) removeOneOffs(ctx context.Context, dir, project string) error {
	// Avoid Compose ps here: an auto-removed one-off can disappear between its list and inspect calls.
	output, err := d.output(ctx, dir, "container", "ls", "--all", "--quiet", "--no-trunc",
		"--filter", "label=com.docker.compose.project="+project, "--filter", "label="+composeOneOffLabel+"=True")
	if err != nil {
		return err
	}
	for _, id := range strings.Fields(string(output)) {
		if !model.ValidTerminalContainer(id) {
			return errors.New("invalid Docker container ID")
		}
		for {
			err := d.run(ctx, dir, nil, "container", "rm", "--force", id)
			if err == nil {
				break
			}
			var failure dockerError
			if !errors.As(err, &failure) || !strings.HasSuffix(strings.TrimSpace(failure.diagnostic), "removal of container "+id+" is already in progress") {
				return err
			}
			// An auto-removing container can still hold its network until Docker finishes removing it.
			if !wait(ctx, time.Second) {
				return ctx.Err()
			}
		}
	}
	return nil
}

func (d docker) runningContainerStarts(ctx context.Context, dir string, ids []string) map[string]string {
	if len(ids) == 0 {
		return nil
	}
	for _, id := range ids {
		if !model.ValidTerminalContainer(id) {
			return nil
		}
	}
	const format = `{"ID":{{json .Id}},"Status":{{json .State.Status}},"StartedAt":{{json .State.StartedAt}}}`
	output, err := d.output(ctx, dir, append([]string{"container", "inspect", "--format", format}, ids...)...)
	if err != nil {
		return nil
	}
	rows, err := decodeDockerRows[struct{ ID, Status, StartedAt string }](output)
	if err != nil || len(rows) != len(ids) {
		return nil
	}
	starts := make(map[string]string, len(rows))
	for _, c := range rows {
		if c.Status != "running" || c.StartedAt == "" {
			return nil
		}
		starts[c.ID] = c.StartedAt
	}
	return starts
}

func (d docker) configuredPorts(ctx context.Context, dir, id string) ([]publishedPort, error) {
	if !model.ValidTerminalContainer(id) {
		return nil, errors.New("invalid Docker container ID")
	}
	output, err := d.output(ctx, dir, "container", "inspect", "--format", "{{json .HostConfig.PortBindings}}", id)
	if err != nil {
		return nil, err
	}
	var bindings map[string][]struct{ HostPort string }
	if err := json.Unmarshal(output, &bindings); err != nil {
		return nil, err
	}
	var ports []publishedPort
	for target, entries := range bindings {
		_, protocol, _ := strings.Cut(target, "/")
		for _, entry := range entries {
			if port, err := strconv.Atoi(entry.HostPort); err == nil && port > 0 {
				ports = append(ports, publishedPort{Number: port, Protocol: protocol})
			}
		}
	}
	return ports, nil
}

func (d docker) containerError(ctx context.Context, dir, id string) string {
	output, err := d.output(ctx, dir, "container", "inspect", "--format", "{{json .State.Error}}", id)
	if err != nil {
		return ""
	}
	var detail string
	if json.Unmarshal(output, &detail) != nil {
		return ""
	}
	return detail
}

func decodeDockerRows[T any](output []byte) ([]T, error) {
	var values []T
	decoder := json.NewDecoder(bytes.NewReader(output))
	for {
		var value T
		err := decoder.Decode(&value)
		if errors.Is(err, io.EOF) {
			return values, nil
		}
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
}

type containerStats struct {
	CPUPercent string `json:"CPUPerc"`
	MemUsage   string `json:"MemUsage"`
}

func (d docker) stats(ctx context.Context, containers []container) model.Resources {
	args := []string{"stats", "--no-stream", "--format", "{{json .}}"}
	for _, container := range containers {
		if (container.State == "running" || container.State == "paused") && container.ID != "" {
			args = append(args, container.ID)
		}
	}
	if len(args) == 4 {
		cpu, memory := float64(0), uint64(0)
		return model.Resources{CPUPercent: &cpu, MemoryUsed: &memory}
	}
	output, err := d.output(ctx, d.config, args...)
	if err != nil {
		return model.Resources{}
	}
	stats, err := decodeDockerRows[containerStats](output)
	if err != nil || len(stats) != len(args)-4 {
		return model.Resources{}
	}
	return sumContainerStats(stats)
}

func sumContainerStats(stats []containerStats) model.Resources {
	var cpu float64
	var usedMemory, totalMemory uint64
	validCPU, validMemory := true, true
	for _, sample := range stats {
		percent, err := strconv.ParseFloat(strings.TrimSuffix(sample.CPUPercent, "%"), 64)
		validCPU = validCPU && err == nil && percent >= 0 && !math.IsInf(percent, 0)
		cpu += percent
		used, limit, _ := strings.Cut(sample.MemUsage, "/")
		usedBytes, usedOK := byteAmount(used)
		totalBytes, totalOK := byteAmount(limit)
		validMemory = validMemory && usedOK && totalOK
		usedMemory += usedBytes
		totalMemory += totalBytes
	}
	var resources model.Resources
	if validCPU {
		resources.CPUPercent = &cpu
	}
	if validMemory {
		resources.MemoryUsed = &usedMemory
		resources.MemoryTotal = totalMemory
	}
	return resources
}

func byteAmount(value string) (uint64, bool) {
	value = strings.TrimSpace(value)
	index := strings.IndexFunc(value, func(r rune) bool { return r != '.' && (r < '0' || r > '9') })
	if index < 1 {
		return 0, false
	}
	amount, err := strconv.ParseFloat(value[:index], 64)
	if err != nil || amount < 0 {
		return 0, false
	}
	var unit uint64
	switch value[index:] {
	case "B":
		unit = 1
	case "kB":
		unit = 1000
	case "MB":
		unit = 1000000
	case "GB":
		unit = 1000000000
	case "TB":
		unit = 1000000000000
	case "KiB":
		unit = 1 << 10
	case "MiB":
		unit = 1 << 20
	case "GiB":
		unit = 1 << 30
	case "TiB":
		unit = 1 << 40
	default:
		return 0, false
	}
	return uint64(amount * float64(unit)), true
}

var probeClient = &http.Client{
	Transport: &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func probeHealth(ctx context.Context, probe *apppackage.Probe) bool {
	host := net.ParseIP(probe.Host)
	if host == nil || !host.IsLoopback() || probe.Port < 1 || probe.Port > 65535 {
		return false
	}
	target := url.URL{Scheme: "http", Host: net.JoinHostPort(host.String(), strconv.Itoa(probe.Port)), Path: probe.Path}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(probe.TimeoutSeconds)*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return false
	}
	response, err := probeClient.Do(request)
	if err != nil {
		return false
	}
	response.Body.Close()
	return response.StatusCode >= 200 && response.StatusCode < 300
}

func containerState(plan apppackage.Plan, containers []container) (state, health string) {
	active, complete, checking, healthy := false, true, false, false
	seen := make(map[string]bool, len(containers))
	for _, c := range containers {
		if !isManagedContainer(plan, c) {
			continue
		}
		seen[c.Service] = true
		switch c.State {
		case "running", "restarting", "dead", "paused":
			active = true
		}
		service := plan.Compose.Services[c.Service]
		if service.Init {
			complete = complete && c.State == "exited" && c.ExitCode == 0
			continue
		}
		health := containerHealth(c, service.Healthcheck)
		complete = complete && c.State == "running" && health != "unhealthy"
		checking = checking || health == "starting"
		healthy = healthy || health == "healthy"
	}
	if !active {
		return "stopped", "unknown"
	}
	if !complete || len(seen) != len(plan.Compose.Services) {
		return "degraded", "unhealthy"
	}
	if checking {
		return "running", "starting"
	}
	if healthy {
		return "running", "healthy"
	}
	return "running", "unknown"
}
