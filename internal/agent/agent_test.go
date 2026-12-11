package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"duckyard/internal/model"
)

// testController serves the Controller's Agent operation endpoints. Polls receive
// the queued tasks in order and stop the Agent once none remain. Result deliveries
// receive the scripted statuses in order; an unscripted delivery also stops the
// Agent, so a retry loop fails the test at its first extra attempt.
type testController struct {
	t        *testing.T
	stop     context.CancelFunc
	tasks    []model.Task
	statuses []int

	mu       sync.Mutex
	requests []string
	results  []model.TaskResult
}

func connectController(t *testing.T, a *agent, stop context.CancelFunc, tasks []model.Task, statuses ...int) *testController {
	t.Helper()
	c := &testController{t: t, stop: stop, tasks: tasks, statuses: statuses}
	server := httptest.NewServer(c)
	t.Cleanup(server.Close)
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	a.client = controller{base: base, client: server.Client()}
	return c
}

func (c *testController) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	request := r.Method + " " + strings.TrimPrefix(r.URL.Path, agentAPI)
	if r.Method == http.MethodPost && strings.HasSuffix(request, "/events") {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	c.requests = append(c.requests, request)
	switch {
	case request == "GET /operations/next" && len(c.tasks) != 0:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(c.tasks[0])
		c.tasks = c.tasks[1:]
	case request == "GET /operations/next":
		c.stop()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && strings.HasSuffix(request, "/complete"):
		var result model.TaskResult
		if err := json.NewDecoder(r.Body).Decode(&result); err != nil {
			c.t.Errorf("decode delivered result: %v", err)
		}
		c.results = append(c.results, result)
		if len(c.results) > len(c.statuses) {
			c.stop()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(c.statuses[len(c.results)-1])
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (c *testController) observed() ([]string, []model.TaskResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.requests), slices.Clone(c.results)
}

// checkAcknowledged checks that every delivery carried the task's result and that a
// restarted Agent finds the result marked as reported.
func checkAcknowledged(t *testing.T, a *agent, task model.Task, results []model.TaskResult) {
	t.Helper()
	for _, result := range results {
		report := result.Report
		if result.Generation != task.Deployment.Generation || !result.Success || report == nil || report.DeploymentID != task.Deployment.ID ||
			report.Generation != task.Deployment.Generation || report.State != "running" {
			t.Errorf("delivered result = %+v, report = %+v", result, report)
		}
	}
	journal, err := openJournal(a.store.root)
	if err != nil {
		t.Fatal(err)
	}
	if receipt := journal.load(task.Deployment.ID).Operation; receipt.ID != task.OperationID || receipt.Result == nil || !receipt.Reported {
		t.Errorf("receipt after restart = %+v", receipt)
	}
}

func TestAgentRetriesResultDeliveryUntilAcknowledged(t *testing.T) {
	a, _, install := testAgent(t)
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	c := connectController(t, a, stop, []model.Task{install}, http.StatusInternalServerError, http.StatusNoContent)
	a.operations(ctx)

	requests, results := c.observed()
	complete := "POST /operations/" + install.OperationID + "/complete"
	if want := []string{"GET /operations/next", complete, complete, "GET /operations/next"}; !slices.Equal(requests, want) {
		t.Errorf("Controller requests = %q, want %q", requests, want)
	}
	checkAcknowledged(t, a, install, results)
}

func TestRecoveryDeliversUnreportedResultBeforePolling(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
	}{
		{name: "accepted", status: http.StatusNoContent},
		{name: "unknown Agent", status: http.StatusForbidden},
		{name: "operation of another Host", status: http.StatusNotFound},
		{name: "stale generation", status: http.StatusConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, _, install := testAgent(t)
			if result := runTask(t, a, install); !result.Success {
				t.Fatalf("install result = %#v", result)
			}
			journal, err := openJournal(a.store.root)
			if err != nil {
				t.Fatal(err)
			}
			a.store = journal
			ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
			defer stop()
			c := connectController(t, a, stop, nil, test.status)
			a.operations(ctx)

			requests, results := c.observed()
			if want := []string{"POST /operations/" + install.OperationID + "/complete", "GET /operations/next"}; !slices.Equal(requests, want) {
				t.Errorf("Controller requests = %q, want %q", requests, want)
			}
			checkAcknowledged(t, a, install, results)
		})
	}
}
