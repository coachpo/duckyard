package agent

import (
	"encoding/pem"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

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
