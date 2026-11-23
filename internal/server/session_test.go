package server

import (
	"bufio"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"duckyard/internal/model"
)

func sessionRequest(t *testing.T, f *fixture, method, path string, cookie *http.Cookie, basic bool) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, f.http.URL+api+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if basic {
		req.SetBasicAuth("admin", testPassword)
	}
	response, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { response.Body.Close() })
	return response
}

func loginCookie(t *testing.T, f *fixture) *http.Cookie {
	t.Helper()
	body := strings.NewReader(`{"password":"` + testPassword + `"}`)
	response, err := f.client.Post(f.http.URL+api+"/session", "application/json", body)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("login returned %s", response.Status)
	}
	for _, cookie := range response.Cookies() {
		if cookie.Name == sessionCookie {
			return cookie
		}
	}
	t.Fatal("login did not create a session cookie")
	return nil
}

func startLogStream(t *testing.T, f *fixture, cookie *http.Cookie, basic bool) *bufio.Scanner {
	t.Helper()
	response := sessionRequest(t, f, http.MethodGet, "/instances/stream-app/logs?follow=true", cookie, basic)
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("log stream returned %s, %s", response.Status, response.Header.Get("Content-Type"))
	}
	scanner := bufio.NewScanner(response.Body)
	if !scanner.Scan() || scanner.Text() != ": connected" {
		t.Fatalf("missing stream greeting: %q, %v", scanner.Text(), scanner.Err())
	}
	return scanner
}

func expectSessionStreamClosed(t *testing.T, stream *bufio.Scanner) {
	t.Helper()
	for stream.Scan() {
		if strings.HasPrefix(stream.Text(), "data: ") {
			t.Fatalf("received log data from closed session: %s", stream.Text())
		}
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("stream did not close normally: %v", err)
	}
}

func installStreamFixture(t *testing.T, f *fixture, host string) model.Instance {
	t.Helper()
	f.request(f.client, true, http.MethodPost, "/instances", installRequest{
		AppID: "whoami", InstanceID: "stream-app", HostID: host,
		Config: map[string]any{"API_TOKEN": "sample-configured-secret"},
	}, "", http.StatusAccepted)
	return extract[model.Instance](t, f.request(f.client, true, http.MethodGet, "/instances/stream-app", nil, "", http.StatusOK))
}

func TestLogoutClosesCookieLogStreamAndKeepsBasicStream(t *testing.T) {
	f := newFixture(t)
	host, certificate := f.enroll("Streaming Host")
	instance := installStreamFixture(t, f, host)
	cookie := loginCookie(t, f)
	cookieStream := startLogStream(t, f, cookie, false)
	basicStream := startLogStream(t, f, cookie, true)

	response := sessionRequest(t, f, http.MethodDelete, "/session", cookie, false)
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("logout returned %s", response.Status)
	}
	f.request(f.tlsClient(certificate), false, http.MethodPost, "/agent/heartbeat",
		model.Heartbeat{
			RuntimeStatus: "ready",
			Instances: []model.InstanceReport{{
				DeploymentID: instance.DeploymentID,
				Generation:   instance.Generation,
				State:        "running",
				Logs:         []model.LogLine{{Service: "web", Line: "new activity"}},
			}},
		}, "", http.StatusNoContent)

	expectSessionStreamClosed(t, cookieStream)
	for basicStream.Scan() {
		if strings.Contains(basicStream.Text(), "new activity") {
			return
		}
	}
	t.Fatalf("Basic Auth stream did not receive a later log: %v", basicStream.Err())
}

func TestSessionExpiryClosesCookieLogStream(t *testing.T) {
	f := newFixture(t)
	host, _ := f.enroll("Streaming Host")
	installStreamFixture(t, f, host)
	cookie := loginCookie(t, f)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	key := fingerprint([]byte(cookie.Value))
	f.server.mu.Lock()
	f.server.sessions[key].cancel()
	f.server.sessions[key] = adminSession{ctx: ctx, cancel: cancel}
	f.server.mu.Unlock()

	expectSessionStreamClosed(t, startLogStream(t, f, cookie, false))
	response := sessionRequest(t, f, http.MethodGet, "/session", cookie, false)
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired session returned %s", response.Status)
	}
}
