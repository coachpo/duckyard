package agent

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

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
