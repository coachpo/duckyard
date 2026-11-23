package server

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"duckyard/internal/model"
)

func TestMissingAuthorityPreservesEnrolledHostTrust(t *testing.T) {
	f := newFixture(t)
	_, certificate := f.enroll("Existing Host")
	f.stop()

	authorityPath := filepath.Join(f.config.StateDir, "authority.pem")
	savedAuthority := filepath.Join(t.TempDir(), "authority.pem")
	publicCAPath := filepath.Join(f.config.StateDir, "ca.crt")
	publicCA, err := os.ReadFile(publicCAPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(authorityPath, savedAuthority); err != nil {
		t.Fatal(err)
	}

	app, err := Open(f.config)
	if err == nil {
		app.Close()
		t.Fatal("started with an enrolled Host and no original CA")
	}
	if !strings.Contains(err.Error(), "authority.pem") {
		t.Fatalf("startup error does not identify the CA file: %v", err)
	}
	if _, err := os.Stat(authorityPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected CA file to remain absent while startup failed: %v", err)
	}
	after, err := os.ReadFile(publicCAPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(publicCA, after) {
		t.Fatal("the published CA changed while startup failed")
	}

	if err := os.Rename(savedAuthority, authorityPath); err != nil {
		t.Fatal(err)
	}
	f.start()
	f.request(f.tlsClient(certificate), false, http.MethodPost, "/agent/heartbeat",
		model.Heartbeat{RuntimeStatus: "ready"}, "", http.StatusNoContent)
}
