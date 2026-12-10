package agent

import (
	"context"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAgentReportsEnrollmentRejection(t *testing.T) {
	const token = "enrollment-test-token"
	for _, test := range []struct {
		name        string
		status      int
		contentType string
		body        string
		want        string
	}{
		{
			name: "invalid or expired token", status: http.StatusUnauthorized, contentType: "application/problem+json",
			body: `{"status":401,"code":"INVALID_ENROLLMENT_TOKEN","detail":"` + token + `"}`,
			want: "enroll Agent: Controller returned HTTP 401. The enrollment token is invalid or expired. Generate a new token in Hosts and retry enrollment.",
		},
		{
			name: "token bound to another identity", status: http.StatusConflict, contentType: "application/problem+json; charset=utf-8",
			body: `{"status":409,"code":"TOKEN_USED","detail":"` + token + `"}`,
			want: "enroll Agent: Controller returned HTTP 409. This token is already bound to another Host identity. For that Host, retry with its original Agent state directory. To register a new Host, generate a new token in Hosts.",
		},
		{
			name: "unknown code", status: http.StatusUnauthorized, contentType: "application/problem+json",
			body: `{"status":401,"code":"` + token + `","detail":"` + token + `"}`,
			want: "enroll Agent: Controller returned HTTP 401",
		},
		{
			name: "invalid JSON", status: http.StatusUnauthorized, contentType: "application/problem+json",
			body: `{"status":401,"code":"INVALID_ENROLLMENT_TOKEN"}` + token,
			want: "enroll Agent: Controller returned HTTP 401",
		},
		{
			name: "unexpected response type", status: http.StatusConflict, contentType: "text/plain",
			body: `{"status":409,"code":"TOKEN_USED"}`,
			want: "enroll Agent: Controller returned HTTP 409",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != agentAPI+"/enroll" {
					t.Errorf("unexpected registration request: %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("Content-Type", test.contentType)
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			}))
			defer server.Close()
			root := t.TempDir()
			ca := filepath.Join(root, "ca.pem")
			certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
			if err := os.WriteFile(ca, certificate, 0600); err != nil {
				t.Fatal(err)
			}
			err := Run(t.Context(), Config{
				ServerURL: server.URL, CAFile: ca, StateDir: filepath.Join(root, "state"), Name: "enrollment-test-host",
				EnrollmentToken: token, DockerSocket: "/var/run/docker.sock", HeartbeatInterval: time.Second,
			})
			if err == nil || err.Error() != test.want {
				t.Errorf("enrollment error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestAgentPollAdvertisesDataInheritance(t *testing.T) {
	a, _, _ := testAgent(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	requests := make(chan *http.Request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r
		w.WriteHeader(http.StatusNoContent)
		cancel()
	}))
	defer server.Close()
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	a.client = controller{base: base, client: server.Client()}
	a.operations(ctx)
	select {
	case req := <-requests:
		if req.Method != http.MethodGet || req.URL.Path != agentAPI+"/operations/next" || req.URL.Query().Get("dataInheritance") != "true" {
			t.Fatalf("Agent poll = %s %s", req.Method, req.URL)
		}
	default:
		t.Fatal("the Agent did not poll for a task")
	}
}

func TestControllerRejectsEmptyQueryInServerURL(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(ca, certificate, 0600); err != nil {
		t.Fatal(err)
	}

	config := Config{ServerURL: server.URL + "/", CAFile: ca}
	controller, _, err := newController(config)
	if err != nil || controller.base.String() != server.URL {
		t.Fatalf("valid HTTPS origin with trailing slash should be accepted: %v", err)
	}
	for _, suffix := range []string{"?", "/?"} {
		config.ServerURL = server.URL + suffix
		if _, _, err := newController(config); err == nil {
			t.Errorf("accepted HTTPS URL with empty query: %s", config.ServerURL)
		}
	}
}

func TestControllerRejectsPortOnlyServerURL(t *testing.T) {
	_, _, err := newController(Config{ServerURL: "https://:8443"})
	if err == nil || err.Error() != "server must be an HTTPS origin" {
		t.Fatalf("port-only URL should fail origin validation, got %v", err)
	}
}
