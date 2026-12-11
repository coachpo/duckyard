package server

import (
	"bufio"
	"bytes"
	"context"
	"io"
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

type originCase struct {
	name, origin, fetchSite string
	allowed                 bool
}

func originCases(f *fixture) []originCase {
	return []originCase{
		{name: "foreign Origin", origin: "https://other.example"},
		{name: "opaque Origin", origin: "null"},
		{name: "Sec-Fetch-Site cross-site", fetchSite: "cross-site"},
		{name: "Sec-Fetch-Site same-site", fetchSite: "same-site"},
		{name: "matching Origin", origin: f.http.URL, allowed: true},
		{name: "matching Origin and Sec-Fetch-Site same-origin", origin: f.http.URL, fetchSite: "same-origin", allowed: true},
		// Command-line clients send neither header.
		{name: "no Origin or Sec-Fetch-Site", allowed: true},
	}
}

func originRequest(t *testing.T, f *fixture, c originCase, method, path string, body any, cookie *http.Cookie, basic bool) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, f.http.URL+api+path, bytes.NewReader(encode(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.origin != "" {
		req.Header.Set("Origin", c.origin)
	}
	if c.fetchSite != "" {
		req.Header.Set("Sec-Fetch-Site", c.fetchSite)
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
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response, raw
}

func TestLoginRejectsCrossOriginRequests(t *testing.T) {
	f := newFixture(t)
	for _, c := range originCases(f) {
		response, raw := originRequest(t, f, c, http.MethodPost, "/session", map[string]string{"password": testPassword}, nil, false)
		cookies := response.Cookies()
		if c.allowed {
			if response.StatusCode != http.StatusOK || len(cookies) != 1 || cookies[0].Name != sessionCookie {
				t.Errorf("login with %s = %d with %d cookies, want 200 with a session cookie: %s", c.name, response.StatusCode, len(cookies), raw)
			}
		} else if problem := extract[apiError](t, raw); response.StatusCode != http.StatusForbidden || problem.Code != "CROSS_ORIGIN" || len(cookies) != 0 {
			t.Errorf("login with %s = %d %q with %d cookies, want 403 CROSS_ORIGIN without a cookie", c.name, response.StatusCode, problem.Code, len(cookies))
		}
	}
}

func TestAdminWritesRejectCrossOriginRequests(t *testing.T) {
	f := newFixture(t)
	hostID, _ := f.enroll("Origin Host")
	path := "/hosts/" + hostID
	response, raw := originRequest(t, f, originCase{origin: f.http.URL}, http.MethodPost, "/session", map[string]string{"password": testPassword}, nil, false)
	if response.StatusCode != http.StatusOK || len(response.Cookies()) != 1 {
		t.Fatalf("same-origin login = %d: %s", response.StatusCode, raw)
	}
	cookie := response.Cookies()[0]
	label := func() string {
		t.Helper()
		return extract[model.Host](t, f.request(f.client, true, http.MethodGet, path, nil, "", http.StatusOK)).Labels["request"]
	}
	cases := originCases(f)
	// Browsers also replay cached Basic Auth credentials on cross-site requests.
	for _, auth := range []struct {
		name   string
		cookie *http.Cookie
		basic  bool
	}{{"cookie", cookie, false}, {"Basic Auth", nil, true}} {
		for _, c := range cases {
			before, sent := label(), auth.name+" with "+c.name
			body := map[string]any{"labels": map[string]string{"request": sent}}
			response, raw := originRequest(t, f, c, http.MethodPatch, path, body, auth.cookie, auth.basic)
			after := label()
			if c.allowed {
				if response.StatusCode != http.StatusOK || after != sent {
					t.Errorf("%s: PATCH = %d with label %q, want 200 with %q: %s", sent, response.StatusCode, after, sent, raw)
				}
			} else if problem := extract[apiError](t, raw); response.StatusCode != http.StatusForbidden || problem.Code != "CROSS_ORIGIN" || after != before {
				t.Errorf("%s: PATCH = %d %q with label %q, want 403 CROSS_ORIGIN with %q", sent, response.StatusCode, problem.Code, after, before)
			}
		}
	}
}
