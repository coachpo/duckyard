package server

import (
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"duckyard/internal/model"
)

func TestHostUpdateReplacesLabelsOnlyWhenProvided(t *testing.T) {
	f := newFixture(t)
	hostID, _ := f.enroll("Host")
	path := "/hosts/" + hostID
	update := func(body map[string]any, status string, labels map[string]string) {
		t.Helper()
		updated := extract[model.Host](t, f.request(f.client, true, http.MethodPatch, path, body, "", http.StatusOK))
		stored := extract[model.Host](t, f.request(f.client, true, http.MethodGet, path, nil, "", http.StatusOK))
		for view, host := range map[string]model.Host{"response": updated, "stored Host": stored} {
			if host.ManagementStatus != status || !maps.Equal(host.Labels, labels) {
				t.Fatalf("PATCH %s: %s is %s with labels %v, want %s with %v", encode(body), view, host.ManagementStatus, host.Labels, status, labels)
			}
		}
	}
	lab := map[string]string{"zone": "lab", "rack": "r1"}
	update(map[string]any{"labels": lab}, "active", lab)
	update(map[string]any{"managementStatus": "maintenance"}, "maintenance", lab)
	home := map[string]string{"zone": "home"}
	update(map[string]any{"labels": home}, "maintenance", home)
	update(map[string]any{"managementStatus": "active"}, "active", home)
	update(map[string]any{"labels": map[string]string{}}, "active", map[string]string{})
}

func TestHostUpdateRejectsInvalidStatusAndLabels(t *testing.T) {
	f := newFixture(t)
	hostID, _ := f.enroll("Host")
	path := "/hosts/" + hostID
	labels := map[string]string{"zone": "lab"}
	f.request(f.client, true, http.MethodPatch, path, map[string]any{"labels": labels}, "", http.StatusOK)
	for _, invalid := range []struct {
		body map[string]any
		code string
	}{
		{map[string]any{"managementStatus": "offline", "labels": map[string]string{"zone": "home"}}, "INVALID_MANAGEMENT_STATUS"},
		{map[string]any{"managementStatus": "maintenance", "labels": map[string]string{"": "blank"}}, "INVALID_HOST_LABEL"},
		{map[string]any{"managementStatus": "maintenance", "labels": map[string]string{" ": "blank"}}, "INVALID_HOST_LABEL"},
		{map[string]any{"labels": map[string]string{strings.Repeat("k", 65): "long key"}}, "INVALID_HOST_LABEL"},
		{map[string]any{"labels": map[string]string{"zone": strings.Repeat("v", 129)}}, "INVALID_HOST_LABEL"},
	} {
		problem := extract[apiError](t, f.request(f.client, true, http.MethodPatch, path, invalid.body, "", http.StatusUnprocessableEntity))
		if problem.Code != invalid.code {
			t.Errorf("PATCH %s: got %s, want %s", encode(invalid.body), problem.Code, invalid.code)
		}
	}
	host := extract[model.Host](t, f.request(f.client, true, http.MethodGet, path, nil, "", http.StatusOK))
	if host.ManagementStatus != "active" || !maps.Equal(host.Labels, labels) {
		t.Fatalf("rejected updates changed the Host to %s with labels %v", host.ManagementStatus, host.Labels)
	}
	longest := map[string]string{strings.Repeat("k", 64): strings.Repeat("v", 128)}
	f.request(f.client, true, http.MethodPatch, path, map[string]any{"labels": longest}, "", http.StatusOK)
}

func TestHostMaintenanceBlocksInstallsUntilReactivated(t *testing.T) {
	f := newFixture(t)
	hostID, _ := f.enroll("Host")
	setStatus := func(status string) {
		t.Helper()
		f.request(f.client, true, http.MethodPatch, "/hosts/"+hostID, map[string]string{"managementStatus": status}, "", http.StatusOK)
	}
	input := installRequest{AppID: "whoami", InstanceID: "test-app", HostID: hostID, Config: map[string]any{"API_TOKEN": "test-value"}}
	// Clients resend an unchanged install with its original key, so a rejection must not consume it.
	const key = "install-attempt"
	setStatus("maintenance")
	problem := extract[apiError](t, f.request(f.client, true, http.MethodPost, "/instances", input, key, http.StatusConflict))
	if problem.Code != "HOST_MAINTENANCE" {
		t.Fatalf("install on a Host in maintenance returned %s, want HOST_MAINTENANCE", problem.Code)
	}
	f.request(f.client, true, http.MethodGet, "/instances/"+input.InstanceID, nil, "", http.StatusNotFound)
	operations := extract[[]model.Operation](t, f.request(f.client, true, http.MethodGet, "/operations", nil, "", http.StatusOK))
	if len(operations) != 0 {
		t.Fatalf("rejected install enqueued operations: %+v", operations)
	}

	setStatus("active")
	f.request(f.client, true, http.MethodPost, "/instances", input, key, http.StatusAccepted)
}

func TestSystemStatusSeparatesConnectivityFromDockerReadiness(t *testing.T) {
	f := newFixture(t)
	response, err := f.client.Get(f.http.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("health check with no enrolled Hosts: HTTP %d", response.StatusCode)
	}
	f.request(f.client, false, "GET", "/system/status", nil, "", 401)
	id, cert := f.enroll("Fixture")
	check := func(online, cores int) {
		t.Helper()
		status := extract[struct{ HostCount, OnlineHostCount int }](t, f.request(f.client, true, "GET", "/system/status", nil, "", 200))
		resources := extract[model.Resources](t, f.request(f.client, true, "GET", "/system/resources", nil, "", 200))
		if status.HostCount != 1 || status.OnlineHostCount != online || resources.CPUCores != cores {
			t.Fatalf("system status=%+v cores=%d, want %d online with %d cores", status, resources.CPUCores, online, cores)
		}
	}
	check(0, 0)
	heartbeat := model.Heartbeat{RuntimeStatus: "not_ready", Resources: model.Resources{CPUCores: 4}}
	f.request(f.tlsClient(cert), false, "POST", "/agent/heartbeat", heartbeat, "", 204)
	check(1, 4)
	host := extract[model.Host](t, f.request(f.client, true, "GET", "/hosts/"+id, nil, "", 200))
	past := time.Now().Add(-time.Hour)
	host.LastSeen = &past
	if _, err := f.server.store.db.Exec("UPDATE hosts SET body=? WHERE id=?", encode(host), id); err != nil {
		t.Fatal(err)
	}
	check(0, 0)
	last := extract[model.Resources](t, f.request(f.client, true, "GET", "/hosts/"+id+"/stats", nil, "", 200))
	if last.CPUCores != 4 {
		t.Fatal("an offline Host lost its last resource sample")
	}
}

func TestEnrollmentRejectsExpiredAndUnknownTokens(t *testing.T) {
	f := newFixture(t)
	newToken := func(name string) string {
		t.Helper()
		created := f.request(f.client, true, http.MethodPost, "/hosts/enrollment-tokens", map[string]string{"name": name}, "", http.StatusCreated)
		return extract[map[string]string](t, created)["token"]
	}
	expire := func(token string) {
		t.Helper()
		past := time.Now().Add(-time.Minute).Unix()
		if _, err := f.server.store.db.Exec("UPDATE enrollments SET expires=? WHERE token_hash=?", past, fingerprint([]byte(token))); err != nil {
			t.Fatal(err)
		}
	}
	enroll := func(token, csr string, status int) []byte {
		t.Helper()
		return f.request(f.client, false, http.MethodPost, "/agent/enroll", map[string]string{"token": token, "csr": csr}, "", status)
	}
	reject := func(token, csr, attempt string) {
		t.Helper()
		if problem := extract[apiError](t, enroll(token, csr, http.StatusUnauthorized)); problem.Code != "INVALID_ENROLLMENT_TOKEN" {
			t.Fatalf("%s: got %s, want INVALID_ENROLLMENT_TOKEN", attempt, problem.Code)
		}
	}
	// Issue both tokens first: issuing a token purges expired ones, which would
	// turn the expired case into an unknown one.
	enrolled, late := newToken("Enrolled Host"), newToken("Late Host")
	_, enrolledCSR := newCSR(t)
	_, lateCSR := newCSR(t)

	expire(late)
	reject(late, lateCSR, "expired token")
	reject("enroll_unknown", lateCSR, "unknown token")
	enroll(enrolled, enrolledCSR, http.StatusCreated)
	expire(enrolled)
	reject(enrolled, enrolledCSR, "retry with the enrolled key after expiry")

	hosts := extract[[]model.Host](t, f.request(f.client, true, http.MethodGet, "/hosts", nil, "", http.StatusOK))
	if len(hosts) != 1 || hosts[0].Name != "Enrolled Host" {
		t.Fatalf("rejected enrollments changed the registered Hosts: %+v", hosts)
	}
}
