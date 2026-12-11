package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"duckyard/internal/model"
)

type cpuSample struct {
	idle  uint64
	total uint64
}

type healthSample struct {
	generation int64
	completed  time.Time
	status     string
	cancel     context.CancelFunc
}

// sampleHistory records a deployment's last collection attempt. A sample cut off
// after it started with less than half of the round left is retried first in the
// next round. One cut off despite a longer start goes last, so it cannot hold
// workers that other deployments need.
type sampleHistory struct {
	attempted      int64
	retry, overran bool
}

func (h sampleHistory) priority() int {
	switch {
	case h.retry:
		return 0
	case h.overran:
		return 2
	default:
		return 1
	}
}

type monitor struct {
	cpu      cpuSample
	round    int64
	samples  map[string]sampleHistory
	probesMu sync.Mutex
	probes   map[string]*healthSample
}

func (a *agent) heartbeats(ctx context.Context, config Config) {
	monitor := &monitor{}
	disconnected := false
	reuseRefused := false
	ticker := time.NewTicker(config.HeartbeatInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		moveErr := a.checkDataMoves()
		if moveErr != nil && !reuseRefused {
			log.Printf("Retained data cannot be reused on this Host: %v", moveErr)
		}
		reuseRefused = moveErr != nil
		heartbeat := model.Heartbeat{
			RuntimeStatus: "not_ready", AgentVersion: version, Architecture: runtime.GOARCH, OS: runtime.GOOS,
			Resources: monitor.resources(config.StateDir), TerminalSupported: true, ManagedStartupSupported: true,
			DataInheritanceSupported: moveErr == nil,
		}
		if ready, detail := a.ready(ctx); ready {
			heartbeat.RuntimeStatus = "ready"
			observations, cancel := context.WithTimeout(ctx, 7*time.Second)
			heartbeat.Instances = monitor.collect(observations, ctx, a)
			cancel()
		} else {
			heartbeat.RuntimeDetail = detail
			monitor.pruneProbes(nil)
		}
		err := a.sendHeartbeat(ctx, heartbeat)
		if err != nil && ctx.Err() == nil && !disconnected {
			log.Printf("Controller connection unavailable: %v", err)
			disconnected = true
		} else if err == nil && disconnected {
			log.Print("Controller connection restored")
			disconnected = false
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *agent) sendHeartbeat(ctx context.Context, heartbeat model.Heartbeat) error {
	batches, err := heartbeatBatches(heartbeat, model.MaxHeartbeatBodyBytes)
	if err != nil {
		return err
	}
	for _, batch := range batches {
		send, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, err := a.client.request(send, http.MethodPost, "/heartbeat", batch, nil)
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}

func heartbeatBatches(heartbeat model.Heartbeat, limit int) ([]model.Heartbeat, error) {
	reports := heartbeat.Instances
	if len(reports) == 0 {
		return []model.Heartbeat{heartbeat}, nil
	}
	heartbeat.Instances = []model.InstanceReport{}
	base, err := json.Marshal(heartbeat)
	if err != nil {
		return nil, err
	}
	var batches []model.Heartbeat
	size := len(base)
	for _, report := range reports {
		encoded, err := json.Marshal(report)
		if err != nil {
			return nil, err
		}
		if len(base)+len(encoded) > limit {
			// Preserve state and metrics when an individual log tail cannot fit.
			report.Logs = nil
			encoded, err = json.Marshal(report)
			if err != nil {
				return nil, err
			}
			if len(base)+len(encoded) > limit {
				continue
			}
		}
		added := len(encoded)
		if len(heartbeat.Instances) != 0 {
			added++
		}
		if size+added > limit {
			batches = append(batches, heartbeat)
			heartbeat.Instances = []model.InstanceReport{}
			size = len(base)
			added = len(encoded)
		}
		heartbeat.Instances = append(heartbeat.Instances, report)
		size += added
	}
	return append(batches, heartbeat), nil
}

func (m *monitor) collect(ctx, probeContext context.Context, a *agent) []model.InstanceReport {
	records := a.store.active()
	m.pruneProbes(records)
	m.round++
	// Within each priority, start with the deployments attempted longest ago,
	// so a round that runs out of time does not cut off the same ones again.
	slices.SortFunc(records, func(x, y deploymentRecord) int {
		left, right := m.samples[x.Deployment.ID], m.samples[y.Deployment.ID]
		return cmp.Or(cmp.Compare(left.priority(), right.priority()), cmp.Compare(left.attempted, right.attempted),
			cmp.Compare(x.Deployment.ID, y.Deployment.ID))
	})
	type sample struct {
		attempted, late, completed bool
		report                     *model.InstanceReport
	}
	deadline, bounded := ctx.Deadline()
	budget := time.Until(deadline)
	samples := make([]sample, len(records))
	jobs := make(chan int, len(records))
	for i := range records {
		jobs <- i
	}
	close(jobs)
	var workers sync.WaitGroup
	for range min(len(records), 4) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for i := range jobs {
				if ctx.Err() != nil {
					return
				}
				late := bounded && time.Until(deadline) < budget/2
				report := m.snapshot(ctx, probeContext, a, records[i])
				// An interrupted command leaves a missing or partial sample.
				samples[i] = sample{attempted: true, late: late, completed: report != nil && ctx.Err() == nil, report: report}
			}
		}()
	}
	workers.Wait()
	result := make([]model.InstanceReport, 0, len(records))
	history := make(map[string]sampleHistory, len(records))
	for i, sample := range samples {
		id := records[i].Deployment.ID
		recorded := m.samples[id]
		if sample.attempted {
			recorded = sampleHistory{
				attempted: m.round,
				retry:     !sample.completed && sample.late,
				overran:   !sample.completed && !sample.late,
			}
		}
		history[id] = recorded
		if sample.report != nil {
			result = append(result, *sample.report)
		}
	}
	m.samples = history
	return result
}

func (m *monitor) snapshot(ctx, probeContext context.Context, a *agent, record deploymentRecord) *model.InstanceReport {
	d := record.Deployment
	dir := filepath.Join(a.projects, d.ID)
	definition := record.Runtime
	report := model.InstanceReport{DeploymentID: d.ID, Generation: d.Generation, State: "unknown", Health: "unknown"}
	containers, err := a.runtime.containers(ctx, dir, d.ComposeProject, definition.Generation)
	if err != nil {
		return nil
	}
	report.State, report.Health = containerState(definition.Plan, containers)
	report.Services = serviceReports(definition.Plan, containers)
	report.TerminalTargets = runningTerminalTargets(definition.Plan, containers)
	if report.State == "running" && report.Health != "starting" && definition.Plan.Health != nil {
		report.Health = m.probe(probeContext, record)
	} else {
		m.probesMu.Lock()
		m.discardProbe(d.ID)
		m.probesMu.Unlock()
	}
	output, err := a.runtime.compose(ctx, dir, d.ComposeProject, definition.Generation, "logs", "--no-color", "--timestamps", "--tail", strconv.Itoa(maxLogLines))
	if err == nil {
		report.Logs = parseLogs(output, containers, record.Redact)
	}
	report.Resources = a.runtime.stats(ctx, containers)
	return &report
}

func (m *monitor) pruneProbes(records []deploymentRecord) {
	generations := make(map[string]int64, len(records))
	for _, record := range records {
		generations[record.Deployment.ID] = record.Deployment.Generation
	}
	m.probesMu.Lock()
	defer m.probesMu.Unlock()
	for id, sample := range m.probes {
		if generations[id] != sample.generation {
			m.discardProbe(id)
		}
	}
}

func (m *monitor) discardProbe(id string) {
	if sample := m.probes[id]; sample != nil {
		if sample.cancel != nil {
			sample.cancel()
		}
		delete(m.probes, id)
	}
}

func (m *monitor) probe(ctx context.Context, record deploymentRecord) string {
	d := record.Deployment
	definition := record.Runtime.Plan.Health
	m.probesMu.Lock()
	defer m.probesMu.Unlock()
	sample := m.probes[d.ID]
	if sample == nil {
		status := "starting"
		if result := record.Operation.Result; result != nil && result.Report != nil {
			switch result.Report.Health {
			case "healthy", "unhealthy":
				status = result.Report.Health
			}
		}
		sample = &healthSample{status: status, generation: d.Generation}
		if m.probes == nil {
			m.probes = make(map[string]*healthSample)
		}
		m.probes[d.ID] = sample
	}
	if sample.cancel == nil && time.Since(sample.completed) >= time.Duration(definition.IntervalSeconds)*time.Second {
		probeCtx, cancel := context.WithCancel(ctx)
		sample.cancel = cancel
		go func() {
			defer cancel()
			passed := probeHealth(probeCtx, definition)
			m.probesMu.Lock()
			defer m.probesMu.Unlock()
			if m.probes[d.ID] != sample || probeCtx.Err() != nil {
				return
			}
			sample.completed = time.Now()
			sample.cancel = nil
			sample.status = "unhealthy"
			if passed {
				sample.status = "healthy"
			}
		}()
	}
	return sample.status
}

// Redact individual lines because Docker adds its own prefix to each log line.
func secretRedactor(secrets []string) *strings.Replacer {
	var fragments []string
	for _, secret := range secrets {
		for _, fragment := range strings.FieldsFunc(secret, func(char rune) bool { return char == '\n' || char == '\r' }) {
			if fragment != "" && !slices.Contains(fragments, fragment) {
				fragments = append(fragments, fragment)
			}
		}
	}
	slices.SortFunc(fragments, func(a, b string) int { return len(b) - len(a) })
	replacements := make([]string, 0, 2*len(fragments))
	for _, fragment := range fragments {
		replacements = append(replacements, fragment, "[redacted]")
	}
	return strings.NewReplacer(replacements...)
}

func parseLogs(output []byte, containers []container, secrets []string) []model.LogLine {
	serviceByName := make(map[string]string, len(containers))
	for _, c := range containers {
		serviceByName[c.Name] = c.Service
		_, suffix, found := strings.Cut(c.Name, "-"+c.Service+"-")
		if found {
			serviceByName[c.Service+"-"+suffix] = c.Service
		}
	}
	redact := secretRedactor(secrets)
	logs := make([]model.LogLine, 0, maxLogLines)
	for _, line := range strings.Split(strings.ToValidUTF8(string(output), "�"), "\n") {
		if line == "" {
			continue
		}
		name, message, found := strings.Cut(line, " |")
		if !found {
			name, message = "", line
		}
		name = strings.TrimSpace(name)
		if service, ok := serviceByName[name]; ok {
			name = service
		}
		logs = append(logs, model.LogLine{
			Service: limitUTF8(redact.Replace(name), 128),
			Line:    limitUTF8(redact.Replace(strings.TrimPrefix(message, " ")), 4096),
		})
	}
	if len(logs) > maxLogLines {
		logs = logs[len(logs)-maxLogLines:]
	}
	return logs
}

func limitUTF8(value string, size int) string {
	if len(value) <= size {
		return value
	}
	for !utf8.RuneStart(value[size]) {
		size--
	}
	return value[:size]
}

func (m *monitor) resources(stateDir string) model.Resources {
	result := model.Resources{CPUCores: runtime.NumCPU()}
	if cpu, ok := readCPU(); ok {
		if m.cpu.total > 0 && cpu.total > m.cpu.total && cpu.idle >= m.cpu.idle {
			total, idle := cpu.total-m.cpu.total, cpu.idle-m.cpu.idle
			if idle <= total {
				percent := float64(total-idle) * 100 / float64(total)
				result.CPUPercent = &percent
			}
		}
		m.cpu = cpu
	}
	if meminfo, err := os.ReadFile("/proc/meminfo"); err == nil {
		result.MemoryTotal, result.MemoryUsed = memoryUsage(string(meminfo))
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(stateDir, &fs); err == nil {
		result.DiskTotal = uint64(fs.Blocks) * uint64(fs.Bsize)
		if fs.Bavail > 0 {
			result.DiskAvailable = uint64(fs.Bavail) * uint64(fs.Bsize)
		}
	}
	return result
}

func memoryUsage(meminfo string) (uint64, *uint64) {
	var total, available uint64
	var haveAvailable bool
	for _, line := range strings.Split(meminfo, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			value, err := strconv.ParseUint(fields[1], 10, 64)
			if err == nil {
				total = value * 1024
			}
		case "MemAvailable:":
			value, err := strconv.ParseUint(fields[1], 10, 64)
			available, haveAvailable = value*1024, err == nil
		}
	}
	if haveAvailable && total != 0 && available <= total {
		used := total - available
		return total, &used
	}
	return total, nil
}

func readCPU() (cpuSample, bool) {
	content, err := os.ReadFile("/proc/stat")
	if err != nil {
		return cpuSample{}, false
	}
	first, _, _ := strings.Cut(string(content), "\n")
	fields := strings.Fields(first)
	if len(fields) < 9 || fields[0] != "cpu" {
		return cpuSample{}, false
	}
	var sample cpuSample
	// Linux includes guest time in user time, so exclude the separate guest fields.
	for index, field := range fields[1:9] {
		value, err := strconv.ParseUint(field, 10, 64)
		if err != nil {
			return cpuSample{}, false
		}
		sample.total += value
		if index == 3 || index == 4 {
			sample.idle += value
		}
	}
	return sample, true
}
