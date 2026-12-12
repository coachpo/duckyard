package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"duckyard/internal/apppackage"
	"duckyard/internal/model"
)

func TestApplicationLogsRedactSecretsAndKeepUTF8(t *testing.T) {
	containers := []container{{Name: "dy-project-web-1", Service: "web"}}
	output := []byte("web-1  | before multi-first\nweb-1  | multi-last and sample-token\nweb-1  | " + strings.Repeat("界", 2000) + "\n")
	logs := parseLogs(output, containers, []string{"sample-token", "multi-first\nmulti-last"})
	if len(logs) != 3 || logs[0].Service != "web" {
		t.Fatalf("unexpected parsed logs = %#v", logs)
	}
	if logs[0].Line != "before [redacted]" || logs[1].Line != "[redacted] and [redacted]" {
		t.Fatal("parsed logs did not redact complete and multiline secrets")
	}
	if !utf8.ValidString(logs[2].Line) || len(logs[2].Line) > 4096 {
		t.Fatal("a long log entry was truncated incorrectly")
	}
}

func TestDockerLogTailKeepsCompleteRecentLines(t *testing.T) {
	var tail logTail
	write := func(chunk string) {
		t.Helper()
		if n, err := tail.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("Docker output was not drained: wrote %d of %d, %v", n, len(chunk), err)
		}
	}
	write("oldest\n" + strings.Repeat(strings.Repeat("a", 4000)+"\n", 80))
	write("complete ")
	write("before large line\n" + strings.Repeat("b", dockerOutputLimit))
	write("partial credential\ncomplete after large line\n")
	got := string(tail.bytes())
	if len(got) > dockerOutputLimit || strings.Contains(got, "oldest") || strings.Contains(got, "partial credential") {
		t.Fatal("log tail exceeded its limit or retained an evicted or partial line")
	}
	if !strings.HasSuffix(got, "complete before large line\ncomplete after large line\n") {
		t.Fatal("complete recent lines were missing")
	}
}

func TestDockerLogTailKeepsNewestTimestampsAcrossServices(t *testing.T) {
	for _, test := range []struct {
		name  string
		count int
		width int
	}{
		{name: "line limit", count: maxLogLines + 1, width: 10},
		{name: "byte limit", count: 80, width: 4000},
	} {
		t.Run(test.name, func(t *testing.T) {
			const newer = "web-1 | 2026-11-22T10:00:02.000000000Z latest\n"
			const middle = "web-1 | 2026-11-22T10:00:01.000000000Z earlier\n"
			older := "database-1 | 2026-11-22T10:00:00.000000000Z " + strings.Repeat("x", test.width) + "\n"
			var tail logTail
			for _, part := range []string{newer, middle, strings.Repeat(older, test.count)} {
				if _, err := tail.Write([]byte(part)); err != nil {
					t.Fatal(err)
				}
			}
			got := tail.bytes()
			if len(got) > dockerOutputLimit || strings.Count(string(got), "\n") > maxLogLines {
				t.Fatalf("log tail exceeded its bounds: %d bytes", len(got))
			}
			if !strings.HasSuffix(string(got), middle+newer) {
				t.Fatal("older lines delivered later displaced or reordered newer lines")
			}
		})
	}
}

func TestDockerDiagnosticLimitDoesNotCloseStream(t *testing.T) {
	var output boundedOutput
	size := dockerOutputLimit + 1
	if n, err := output.Write(make([]byte, size)); n != size || err != nil || !output.truncated || output.buffer.Len() != dockerOutputLimit {
		t.Fatalf("diagnostic stream boundary: write = %d, %v, buffered = %d", n, err, output.buffer.Len())
	}
}

func TestHeartbeatBatchesRespectEncodedSizeAndReportOrder(t *testing.T) {
	h := model.Heartbeat{RuntimeStatus: "ready", Instances: []model.InstanceReport{
		{DeploymentID: "a", Logs: []model.LogLine{{Service: "web", Line: strings.Repeat("<", 100)}}},
		{DeploymentID: "b", Logs: []model.LogLine{{Service: "web", Line: strings.Repeat("<", 100)}}},
		{DeploymentID: "c", Logs: []model.LogLine{{Service: "web", Line: strings.Repeat("<", 300)}}},
	}}
	const limit = 1024
	batches, err := heartbeatBatches(h, limit)
	if err != nil {
		t.Fatal(err)
	}
	var reports []model.InstanceReport
	for _, batch := range batches {
		body, err := json.Marshal(batch)
		if err != nil || len(body) > limit || batch.RuntimeStatus != "ready" || len(batch.Instances) == 0 {
			t.Fatalf("invalid heartbeat batch: size %d, instances %d, error %v", len(body), len(batch.Instances), err)
		}
		reports = append(reports, batch.Instances...)
	}
	if len(reports) != 3 || reports[0].DeploymentID != "a" || reports[1].DeploymentID != "b" || reports[2].DeploymentID != "c" {
		t.Fatalf("reports missing or out of order: %+v", reports)
	}
	if len(reports[0].Logs) != 1 || len(reports[1].Logs) != 1 || reports[2].Logs != nil {
		t.Fatal("reports lost logs that fit or failed to omit a tail larger than a frame")
	}
}

type samplingRuntime struct {
	onContainers func() error
	logErr       error
	rows         []container
}

func (samplingRuntime) ready(context.Context) (bool, string) { return true, "" }

func (r samplingRuntime) compose(context.Context, string, string, int64, ...string) ([]byte, error) {
	return nil, r.logErr
}

func (r samplingRuntime) containers(context.Context, string, string, int64) ([]container, error) {
	if r.onContainers != nil {
		if err := r.onContainers(); err != nil {
			return nil, err
		}
	}
	if r.rows != nil {
		return r.rows, nil
	}
	return []container{{Service: "web", State: "running"}}, nil
}

func (samplingRuntime) containerError(context.Context, string, string) string { return "" }

func (samplingRuntime) removeOneOffs(context.Context, string, string) error { return nil }

func (samplingRuntime) runningContainerStarts(context.Context, string, []string) map[string]string {
	return nil
}

func (samplingRuntime) configuredPorts(context.Context, string, string) ([]publishedPort, error) {
	return nil, nil
}

func (samplingRuntime) stats(context.Context, []container) model.Resources { return model.Resources{} }

func monitoredDeployment(id string) deploymentRecord {
	return deploymentRecord{
		Deployment: model.Deployment{ID: id, Generation: 1},
		Operation:  receipt{Result: &model.TaskResult{}},
		Runtime: &recipe{
			Generation: 1,
			Plan:       apppackage.Plan{Compose: apppackage.Composition{Services: map[string]apppackage.Service{"web": {}}}},
		},
	}
}

func TestCollectionResumesAfterLastSampledDeployment(t *testing.T) {
	m := monitor{}
	a := &agent{store: &journal{data: make(map[string]deploymentRecord)}}
	for i := range 8 {
		id := fmt.Sprintf("dep-%d", i)
		a.store.data[id] = monitoredDeployment(id)
	}
	for round := range 2 {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		entered := make(chan struct{}, 4)
		a.runtime = samplingRuntime{onContainers: func() error {
			entered <- struct{}{}
			<-ctx.Done()
			return nil
		}}
		result := make(chan []model.InstanceReport, 1)
		go func() { result <- m.collect(ctx, t.Context(), a) }()
		for range 4 {
			select {
			case <-entered:
			case <-ctx.Done():
				cancel()
				t.Fatal("collection did not schedule its first group of deployments")
			}
		}
		cancel()
		reports := <-result
		if len(reports) != 4 {
			t.Fatalf("round %d collected %d deployments", round, len(reports))
		}
		for i, report := range reports {
			if report.DeploymentID != fmt.Sprintf("dep-%d", round*4+i) {
				t.Fatalf("round %d sampled the wrong deployment: %s", round, report.DeploymentID)
			}
		}
	}
}

// budgetRuntime fits one batch of container samples into each round. The batch
// returns only once all of it has started, so it holds exactly the first jobs,
// and it uses most of the round, so later samples start late and end with the
// round's deadline, as an interrupted Docker command does.
type budgetRuntime struct {
	samplingRuntime
	mu      sync.Mutex
	calls   int
	fit     int
	started chan struct{}
}

func (r *budgetRuntime) containers(ctx context.Context, _, _ string, _ int64) ([]container, error) {
	r.mu.Lock()
	r.calls++
	call := r.calls
	if call == r.fit {
		close(r.started)
	}
	r.mu.Unlock()
	if call > r.fit {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	select {
	case <-r.started:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	deadline, _ := ctx.Deadline()
	select {
	case <-time.After(time.Until(deadline) * 3 / 5):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return []container{{Service: "web", State: "running"}}, nil
}

func TestCollectionRetriesSamplesCutOffByTheBudget(t *testing.T) {
	m := monitor{}
	a := &agent{store: &journal{data: make(map[string]deploymentRecord)}}
	for i := range 6 {
		id := fmt.Sprintf("dep-%d", i)
		a.store.data[id] = monitoredDeployment(id)
	}
	runtime := &budgetRuntime{fit: 4}
	a.runtime = runtime
	sampled := func() []string {
		t.Helper()
		runtime.calls, runtime.started = 0, make(chan struct{})
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		var ids []string
		for _, report := range m.collect(ctx, t.Context(), a) {
			ids = append(ids, report.DeploymentID)
		}
		slices.Sort(ids)
		return ids
	}
	if got := sampled(); !slices.Equal(got, []string{"dep-0", "dep-1", "dep-2", "dep-3"}) {
		t.Fatalf("first round sampled %v", got)
	}
	if got := sampled(); !slices.Contains(got, "dep-4") || !slices.Contains(got, "dep-5") {
		t.Fatalf("the next round cut off the same deployments again: sampled %v", got)
	}
}

// stallingRuntime never finishes sampling the listed deployments within a round.
type stallingRuntime struct {
	samplingRuntime
	stalled map[string]bool
}

func (r stallingRuntime) containers(ctx context.Context, dir, _ string, _ int64) ([]container, error) {
	if r.stalled[filepath.Base(dir)] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return []container{{Service: "web", State: "running"}}, nil
}

func TestCollectionKeepsSamplingWhileSomeDeploymentsNeverFinish(t *testing.T) {
	m := monitor{}
	a := &agent{store: &journal{data: make(map[string]deploymentRecord)}}
	stalled := make(map[string]bool)
	for i := range 8 {
		id := fmt.Sprintf("dep-%d", i)
		a.store.data[id] = monitoredDeployment(id)
		stalled[id] = i < 4
	}
	a.runtime = stallingRuntime{stalled: stalled}
	sampled := func() []string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		var ids []string
		for _, report := range m.collect(ctx, t.Context(), a) {
			ids = append(ids, report.DeploymentID)
		}
		slices.Sort(ids)
		return ids
	}
	if got := sampled(); len(got) != 0 {
		t.Fatalf("the first round should spend its budget on the stalled deployments, sampled %v", got)
	}
	for round := 2; round <= 4; round++ {
		if got := sampled(); !slices.Equal(got, []string{"dep-4", "dep-5", "dep-6", "dep-7"}) {
			t.Fatalf("round %d sampled %v; stalled deployments must not hold every worker", round, got)
		}
	}
}

func TestSnapshotsDistinguishUnavailableAndEmptyTelemetry(t *testing.T) {
	m := monitor{}
	record := monitoredDeployment("dep-a")
	a := &agent{runtime: samplingRuntime{onContainers: func() error { return context.DeadlineExceeded }}}
	if got := m.snapshot(t.Context(), t.Context(), a, record); got != nil {
		t.Fatalf("failed container sample created a report: %+v", got)
	}
	a.runtime = samplingRuntime{logErr: errors.New("runtime logs unavailable")}
	if got := m.snapshot(t.Context(), t.Context(), a, record); got == nil || got.Logs != nil {
		t.Fatalf("failed logs were treated as an empty sample: %+v", got)
	}
	a.runtime = samplingRuntime{}
	if got := m.snapshot(t.Context(), t.Context(), a, record); got == nil || got.Logs == nil || len(got.Logs) != 0 {
		t.Fatalf("successful empty logs were treated as missing: %+v", got)
	}
}

func TestSnapshotHealthIgnoresUnmanagedContainers(t *testing.T) {
	web := container{Service: "web", State: "running", Health: "healthy"}
	stoppedWeb := container{Service: "web", State: "exited"}
	oneOff := container{Service: "web", State: "exited", OneOff: "True"}
	runningOneOff := container{Service: "web", State: "running", OneOff: "True"}
	orphan := container{Service: "old-worker", State: "running"}
	for _, test := range []struct {
		name          string
		rows          []container
		state, health string
	}{
		{"running app with exited one-off", []container{web, oneOff}, "running", "healthy"},
		{"running app with orphan", []container{web, orphan}, "running", "healthy"},
		{"only unmanaged containers", []container{runningOneOff, orphan}, "stopped", "unknown"},
		{"stopped app with running one-off", []container{stoppedWeb, runningOneOff}, "stopped", "unknown"},
		{"stopped managed replica", []container{web, stoppedWeb, oneOff, orphan}, "degraded", "unhealthy"},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := monitor{}
			a := &agent{runtime: samplingRuntime{rows: test.rows}}
			report := m.snapshot(t.Context(), t.Context(), a, monitoredDeployment("dep-a"))
			if report == nil || report.State != test.state || report.Health != test.health {
				t.Fatalf("expected %s/%s, got %+v", test.state, test.health, report)
			}
		})
	}
}

func TestManagedReplicasCannotMaskAStoppedContainer(t *testing.T) {
	record := monitoredDeployment("dep-replicas")
	record.Runtime.Plan.Compose.Services["setup"] = apppackage.Service{Init: true}
	running := container{Service: "web", State: "running", Health: "healthy"}
	exited := container{Service: "web", State: "exited", ExitCode: 23}
	for _, rows := range [][]container{{running, exited}, {exited, running}} {
		rows = append(rows, container{Service: "setup", State: "exited"},
			container{Service: "web", State: "exited", OneOff: "True", ExitCode: 33})
		a := &agent{runtime: samplingRuntime{rows: rows}}
		report := new(monitor).snapshot(t.Context(), t.Context(), a, record)
		web := serviceReportFor(t, report, "web")
		if report.State != "degraded" || report.Health != "unhealthy" || web.ExitCode == nil || *web.ExitCode != 23 {
			t.Errorf("first replica %s: state=%s/%s web=%+v", rows[0].State, report.State, report.Health, web)
		}
		for _, condition := range []string{apppackage.ServiceStarted, apppackage.ServiceHealthy} {
			failure := a.awaitService(t.Context(), "", "", record.Runtime, "web", condition, nil)
			if failure == nil || failure.detail.Reason != "exit_nonzero" || failure.detail.ExitCode == nil || *failure.detail.ExitCode != 23 {
				t.Errorf("first replica %s: dependency %s = %+v", rows[0].State, condition, failure)
			}
		}
		for _, desired := range []string{"running", "stopped"} {
			ctx, cancel := context.WithCancel(t.Context())
			a.runtime = samplingRuntime{rows: rows, onContainers: func() error { cancel(); return nil }}
			result := a.verify(ctx, t.TempDir(), record, record.Runtime, desired, nil, false)
			cancel()
			if result.code == "" {
				t.Errorf("first replica %s: verified %s despite mixed replicas", rows[0].State, desired)
			}
		}
		a.runtime = samplingRuntime{rows: rows}
		partial, err := a.snapshotPartialStartup(t.Context(), "", record)
		if err != nil || partial == nil || !partial.Running["web"] {
			t.Fatalf("missing running replica in rollback baseline: %+v, %v", partial, err)
		}
		for _, wasRunning := range []bool{true, false} {
			if !wasRunning {
				delete(partial.Running, "web")
			}
			ctx, cancel := context.WithCancel(t.Context())
			a.runtime = samplingRuntime{rows: rows, onContainers: func() error { cancel(); return nil }}
			result := a.verify(ctx, t.TempDir(), record, record.Runtime, "running", partial, false)
			cancel()
			if (result.code == "") != wasRunning {
				t.Errorf("mixed replicas after rollback: previously running=%t code=%q", wasRunning, result.code)
			}
		}
	}
}

func TestUninstallVerificationRequiresAllProjectContainersToBeGone(t *testing.T) {
	record := monitoredDeployment("dep-a")
	for _, test := range []struct {
		name string
		rows []container
	}{
		{"running one-off", []container{{Service: "web", State: "running", OneOff: "True"}}},
		{"exited orphan", []container{{Service: "old-worker", State: "exited"}}},
		{"empty project", []container{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, desired := range []string{"stopped", "uninstalled"} {
				ctx, cancel := context.WithCancel(t.Context())
				// Check one observation without waiting for the verification deadline.
				a := &agent{runtime: samplingRuntime{rows: test.rows, onContainers: func() error {
					cancel()
					return nil
				}}}
				result := a.verify(ctx, t.TempDir(), record, record.Runtime, desired, nil, false)
				cancel()
				report, verified := result.report, result.code == ""
				wantVerified := desired == "stopped" || len(test.rows) == 0
				if verified != wantVerified || report == nil || report.State != "stopped" {
					t.Errorf("verify %s = %+v, %t; want stopped report, %t", desired, report, verified, wantVerified)
				}
			}
		})
	}
}

func TestHealthProbeOutlivesTelemetryCollection(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			started <- struct{}{}
		}
		select {
		case <-r.Context().Done():
		case <-release:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	host, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	number, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	record := monitoredDeployment("dep-health")
	record.Runtime.Plan.Health = &apppackage.Probe{Host: host, Port: number, Path: "/", IntervalSeconds: 30, TimeoutSeconds: 5}
	m := monitor{}
	a := &agent{runtime: samplingRuntime{}}
	sample, cancelSample := context.WithCancel(t.Context())
	defer cancelSample()
	deadline, cancelProbe := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancelProbe()
	if got := m.snapshot(sample, deadline, a, record); got == nil || got.Health != "starting" {
		t.Fatalf("initial health = %+v", got)
	}
	select {
	case <-started:
	case <-deadline.Done():
		t.Fatal("probe did not start")
	}
	cancelSample()
	if got := m.probe(deadline, record); got != "starting" {
		t.Fatalf("sampling cancellation changed the active probe to %q", got)
	}
	close(release)
	for {
		status := m.probe(deadline, record)
		if status == "healthy" {
			break
		}
		if status != "starting" || !wait(deadline, time.Millisecond) {
			t.Fatalf("probe did not report its successful response: %s", status)
		}
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("made %d simultaneous requests for one deployment generation", got)
	}
}

func TestMemoryMetricsDistinguishZeroFromMissing(t *testing.T) {
	total, used := memoryUsage("MemTotal: 64 kB\nMemAvailable: 0 kB\n")
	if total != 64*1024 || used == nil || *used != total {
		t.Fatalf("expected all reported memory to be used, total = %d, used = %v", total, used)
	}
	_, used = memoryUsage("MemTotal: 64 kB\n")
	if used != nil {
		t.Fatalf("missing MemAvailable produced a measurement: %d", *used)
	}
	stats := sumContainerStats([]containerStats{{CPUPercent: "0.00%", MemUsage: "0B / 64MiB"}})
	if stats.CPUPercent == nil || *stats.CPUPercent != 0 || stats.MemoryUsed == nil || *stats.MemoryUsed != 0 {
		t.Fatalf("measured idle container lost zero readings: %+v", stats)
	}
	stats = sumContainerStats([]containerStats{
		{CPUPercent: "1.00%", MemUsage: "12B / 64MiB"},
		{CPUPercent: "--", MemUsage: "13B / 64MiB"},
	})
	if stats.CPUPercent != nil || stats.MemoryUsed == nil || *stats.MemoryUsed != 25 {
		t.Fatalf("partial CPU sample replaced prior data or discarded valid memory: %+v", stats)
	}
}

func TestDockerContainersCollectsStateWithoutFullComposeOutput(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	restartingID, deadID := strings.Repeat("a", 64), strings.Repeat("b", 64)
	rows := []container{
		{ID: restartingID, State: "restarting"},
		{ID: deadID, State: "dead"},
		{ID: strings.Repeat("c", 64), State: "restarting", ExitCode: 17},
		{ID: strings.Repeat("d", 64), Name: "dy-test-web-1", Service: "web", State: "running", Health: "healthy", OneOff: "False",
			Publishers: []publishedPort{{Number: 8081, Protocol: "tcp"}}},
		{ID: strings.Repeat("e", 64), State: "exited", ExitCode: 4},
	}
	var projected strings.Builder
	for _, row := range rows {
		if err := json.NewEncoder(&projected).Encode(row); err != nil {
			t.Fatal(err)
		}
	}
	largeRow := `{"Command":"` + strings.Repeat("a", 90<<10) + `"}`
	if err := os.WriteFile(filepath.Join(dir, "full.json"), []byte(strings.Repeat(largeRow+"\n", 3)), 0600); err != nil {
		t.Fatal(err)
	}
	fakeDocker := fmt.Sprintf(`#!/bin/sh
shift 4
if [ "$1" = compose ]; then
  case "$*" in
    *' ps --all --no-trunc --format json') exec /bin/cat full.json ;;
    *' ps --all --no-trunc --format '*) printf '%%s' '%s'; exit 0 ;;
    *) exit 1 ;;
  esac
fi
printf '%%s\n' "$*" >> inspect-calls
case "$*" in
  'container inspect --format {{json .State.ExitCode}} %s') printf '23\n' ;;
  'container inspect --format {{json .State.ExitCode}} %s') printf '137\n' ;;
  *) exit 1 ;;
esac
`, projected.String(), restartingID, deadID)
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(fakeDocker), 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := lockDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	d := docker{socket: filepath.Join(dir, "unused.sock"), config: dir, lock: lock}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := d.containers(t.Context(), dir, "dy-test", 1); err == nil {
		t.Fatal("read an untrusted deployment directory")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	got, err := d.containers(t.Context(), dir, "dy-test", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(rows) {
		t.Fatalf("Compose returned %d containers, want %d", len(got), len(rows))
	}
	web := got[3]
	if web.ID != rows[3].ID || web.Name != "dy-test-web-1" || web.Service != "web" || web.State != "running" || web.Health != "healthy" || web.OneOff != "False" ||
		len(web.Publishers) != 1 || web.Publishers[0] != (publishedPort{Number: 8081, Protocol: "tcp"}) {
		t.Fatalf("invalid running container observation: %+v", web)
	}
	for i, want := range []int{23, 137, 17, 0, 4} {
		if got[i].ExitCode != want {
			t.Errorf("container with state %s has exit code %d, want %d", got[i].State, got[i].ExitCode, want)
		}
	}
	calls, err := os.ReadFile(filepath.Join(dir, "inspect-calls"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "container inspect --format {{json .State.ExitCode}} " + restartingID + "\n" +
		"container inspect --format {{json .State.ExitCode}} " + deadID + "\n"; string(calls) != want {
		t.Fatalf("inspect calls = %s, want only containers missing exit codes", calls)
	}
}

func TestDockerStatsIncludePausedContainers(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	const fakeDocker = `#!/bin/sh
if [ "$5" != stats ]; then exit 1; fi
shift 8
for id do
  case "$id" in
    paused-id) printf '%s\n' '{"CPUPerc":"0.00%","MemUsage":"24MiB / 64MiB"}' ;;
    running-id) printf '%s\n' '{"CPUPerc":"1.00%","MemUsage":"12MiB / 64MiB"}' ;;
    *) exit 1 ;;
  esac
done
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(fakeDocker), 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := lockDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	d := docker{socket: filepath.Join(dir, "unused.sock"), config: dir, lock: lock}
	paused := container{ID: "paused-id", State: "paused"}
	running := container{ID: "running-id", State: "running"}
	exited := container{ID: "exited-id", State: "exited"}
	for _, test := range []struct {
		name       string
		containers []container
		cpu        float64
		memory     uint64
	}{
		{name: "paused only", containers: []container{paused}, memory: 24 << 20},
		{name: "running and paused", containers: []container{running, paused, exited}, cpu: 1, memory: 36 << 20},
		{name: "stopped", containers: []container{exited}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := d.stats(t.Context(), test.containers)
			if got.CPUPercent == nil || got.MemoryUsed == nil {
				t.Fatalf("stats missing for %s: %+v", test.name, got)
			}
			if *got.CPUPercent != test.cpu || *got.MemoryUsed != test.memory {
				t.Fatalf("CPU = %g%%, memory = %d B, want %g%% and %d B", *got.CPUPercent, *got.MemoryUsed, test.cpu, test.memory)
			}
		})
	}
}
