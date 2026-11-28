package server

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"duckyard/internal/apppackage"
	"duckyard/internal/model"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS marketplaces (
 id TEXT PRIMARY KEY, body BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS marketplace_packages (
 source_id TEXT NOT NULL REFERENCES marketplaces(id) ON DELETE CASCADE,
 app_id TEXT NOT NULL, version TEXT NOT NULL, app BLOB NOT NULL, compose BLOB NOT NULL,
 PRIMARY KEY (source_id,app_id,version)
);
CREATE TABLE IF NOT EXISTS hosts (
 id TEXT PRIMARY KEY, fingerprint TEXT NOT NULL UNIQUE, body BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS enrollments (
 token_hash TEXT PRIMARY KEY, name TEXT NOT NULL, expires INTEGER NOT NULL,
 csr_hash TEXT, host_id TEXT REFERENCES hosts(id), certificate TEXT
);
CREATE TABLE IF NOT EXISTS instances (
 id TEXT PRIMARY KEY, body BLOB NOT NULL, retired INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS deployments (
 id TEXT PRIMARY KEY, instance_id TEXT NOT NULL UNIQUE REFERENCES instances(id),
 host_id TEXT NOT NULL REFERENCES hosts(id), generation INTEGER NOT NULL, project TEXT NOT NULL UNIQUE
);
CREATE INDEX IF NOT EXISTS host_deployments ON deployments(host_id);
CREATE TABLE IF NOT EXISTS inherited_data (
 deployment_id TEXT PRIMARY KEY REFERENCES deployments(id),
 source_deployment_id TEXT NOT NULL UNIQUE REFERENCES deployments(id)
);
CREATE TABLE IF NOT EXISTS releases (
 id TEXT PRIMARY KEY, instance_id TEXT NOT NULL REFERENCES instances(id), body BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS secrets (
 id TEXT PRIMARY KEY, instance_id TEXT NOT NULL REFERENCES instances(id), value BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS operations (
 id TEXT PRIMARY KEY, instance_id TEXT NOT NULL REFERENCES instances(id), host_id TEXT NOT NULL REFERENCES hosts(id),
 release_id TEXT NOT NULL REFERENCES releases(id), desired_state TEXT NOT NULL, status TEXT NOT NULL,
 body BLOB NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS active_instance_operation ON operations(instance_id)
 WHERE status IN ('queued','running');
CREATE INDEX IF NOT EXISTS host_operations ON operations(host_id,status);
CREATE TABLE IF NOT EXISTS events (
 operation_id TEXT NOT NULL REFERENCES operations(id), phase TEXT NOT NULL, body BLOB NOT NULL,
 UNIQUE(operation_id,phase)
);
CREATE TABLE IF NOT EXISTS install_keys (
 key TEXT PRIMARY KEY, request_hash BLOB NOT NULL, operation_id TEXT NOT NULL REFERENCES operations(id)
);
CREATE TABLE IF NOT EXISTS reports (
 deployment_id TEXT PRIMARY KEY REFERENCES deployments(id), body BLOB NOT NULL
);
`

type release struct {
	ID          string          `json:"id"`
	Source      *packageSource  `json:"source,omitempty"`
	AppYAML     []byte          `json:"appYaml"`
	ComposeYAML []byte          `json:"composeYaml"`
	Plan        apppackage.Plan `json:"plan"`
	Config      map[string]any  `json:"config"`
	Revision    int64           `json:"revision"`
	CreatedAt   time.Time       `json:"createdAt"`
}

type store struct {
	db  *sql.DB
	key []byte
	box cipher.AEAD
}

func openStore(dir string) (*store, error) {
	keyPath := filepath.Join(dir, "secrets.key")
	databasePath := filepath.Join(dir, "duckyard.db")
	key, err := os.ReadFile(keyPath)
	if os.IsNotExist(err) {
		if _, dbErr := os.Stat(databasePath); !os.IsNotExist(dbErr) {
			return nil, fmt.Errorf("existing database requires %s", keyPath)
		}
		key = make([]byte, 32)
		rand.Read(key)
		err = writePrivate(keyPath, key)
	}
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	box, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	dsn := (&url.URL{Scheme: "file", Path: databasePath, RawQuery: "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=synchronous(FULL)"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return &store{db: db, key: key, box: box}, nil
}

func writePrivate(path string, value []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".duckyard-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(value); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func randomID(prefix string) string {
	var entropy [24]byte
	rand.Read(entropy[:])
	return prefix + hex.EncodeToString(entropy[:])
}

func fingerprint(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (s *store) requestHash(body any) []byte {
	mac := hmac.New(sha256.New, s.key)
	mac.Write(encode(body))
	return mac.Sum(nil)
}

func (s *store) putSecret(tx *sql.Tx, instanceID, value string) (string, error) {
	id := randomID("sec_")
	nonce := make([]byte, s.box.NonceSize())
	rand.Read(nonce)
	sealed := s.box.Seal(nonce, nonce, []byte(value), []byte(id+"/"+instanceID))
	_, err := tx.Exec("INSERT INTO secrets VALUES(?,?,?)", id, instanceID, sealed)
	return id, err
}

func (s *store) secret(tx *sql.Tx, instanceID, id string) (string, error) {
	var sealed []byte
	if err := tx.QueryRow("SELECT value FROM secrets WHERE instance_id=? AND id=?", instanceID, id).Scan(&sealed); err != nil {
		return "", err
	}
	return s.openSecret(instanceID, id, sealed)
}

func (s *store) openSecret(instanceID, id string, sealed []byte) (string, error) {
	size := s.box.NonceSize()
	if len(sealed) < size {
		return "", fmt.Errorf("invalid secret record")
	}
	value, err := s.box.Open(nil, sealed[:size], sealed[size:], []byte(id+"/"+instanceID))
	return string(value), err
}

func (s *store) transaction(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// These records use fixed types containing only JSON-compatible data.
func encode(value any) []byte {
	body, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return body
}

func decode(raw []byte, out any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(out)
}

type scanner interface{ Scan(...any) error }

func scanJSON[T any](row scanner) (T, error) {
	var out T
	var body []byte
	if err := row.Scan(&body); err != nil {
		return out, err
	}
	err := decode(body, &out)
	return out, err
}

func collectJSON[T any](rows *sql.Rows, err error) ([]T, error) {
	return collectRows(rows, err, scanJSON[T])
}

func collectRows[T any](rows *sql.Rows, err error, scan func(scanner) (T, error)) ([]T, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func deploymentFor(tx *sql.Tx, instanceID string) (model.Deployment, error) {
	d := model.Deployment{InstanceID: instanceID}
	err := tx.QueryRow("SELECT id,host_id,project,generation FROM deployments WHERE instance_id=?", instanceID).
		Scan(&d.ID, &d.HostID, &d.ComposeProject, &d.Generation)
	return d, err
}
