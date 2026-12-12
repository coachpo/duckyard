package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"duckyard/internal/apppackage"
	"duckyard/internal/model"
)

const journalName = "deployments.json"

type recipe struct {
	Generation int64           `json:"generation"`
	Plan       apppackage.Plan `json:"plan"`
}

type partialStartup struct {
	Running map[string]bool `json:"running,omitempty"`
	// ProbeFailed means Docker reported every resident ready and only the HTTP
	// probe failed, so a rollback restores as usual but does not require the probe.
	ProbeFailed bool `json:"probeFailed,omitempty"`
}

type receipt struct {
	ID             string                  `json:"operationId"`
	Phase          string                  `json:"phase"`
	Failure        string                  `json:"failure,omitempty"`
	FailureDetail  *model.OperationFailure `json:"failureDetail,omitempty"`
	InitAttempts   map[string]string       `json:"initAttempts,omitempty"`
	PartialStartup *partialStartup         `json:"partialStartup,omitempty"`
	Result         *model.TaskResult       `json:"result,omitempty"`
	Reported       bool                    `json:"reported,omitempty"`
}

type deploymentRecord struct {
	Deployment      model.Deployment `json:"deployment"`
	Runtime         *recipe          `json:"runtime,omitempty"`
	Redact          []string         `json:"redact,omitempty"`
	Operation       receipt          `json:"operation"`
	ObsoleteCompose []int64          `json:"obsoleteCompose,omitempty"`
	// A configuration can be the first task to materialize storage and
	// subsequently roll back without leaving a current recipe.
	StorageInitialized bool `json:"storageInitialized,omitempty"`
}

type journal struct {
	root string
	mu   sync.RWMutex
	data map[string]deploymentRecord
}

func privateDirectory(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	return checkPrivateDirectory(path)
}

func checkPrivateDirectory(path string) error {
	stat, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !stat.IsDir() || stat.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("%s must be a private directory (0700)", path)
	}
	return nil
}

func lockDirectory(path string) (*os.File, error) {
	fd, err := syscall.Open(filepath.Join(path, "agent.lock"), syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "agent.lock")
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, fmt.Errorf("agent state directory is already in use: %w", err)
	}
	return file, nil
}

func readPrivate(path string) ([]byte, error) {
	stat, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() || stat.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("%s must be a private regular file", path)
	}
	return os.ReadFile(path)
}

func writePrivate(path string, contents []byte) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".duckyard-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(contents); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func syncDirectory(dir string) error {
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

func saveJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writePrivate(path, data)
}

func openJournal(root string) (*journal, error) {
	data := make(map[string]deploymentRecord)
	content, err := readPrivate(filepath.Join(root, journalName))
	if err == nil {
		if err := json.Unmarshal(content, &data); err != nil {
			return nil, fmt.Errorf("decode local deployment journal: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return &journal{root: root, data: data}, nil
}

func (j *journal) load(id string) deploymentRecord {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.data[id]
}

func (j *journal) active() []deploymentRecord {
	j.mu.RLock()
	defer j.mu.RUnlock()
	active := make([]deploymentRecord, 0, len(j.data))
	for _, deployment := range j.data {
		if deployment.Runtime != nil && deployment.Operation.Result != nil {
			active = append(active, deployment)
		}
	}
	return active
}

func (j *journal) unreported() []deploymentRecord {
	j.mu.RLock()
	defer j.mu.RUnlock()
	var pending []deploymentRecord
	for _, record := range j.data {
		if record.Operation.Result != nil && !record.Operation.Reported {
			pending = append(pending, record)
		}
	}
	return pending
}

func (j *journal) pendingCleanup() []deploymentRecord {
	j.mu.RLock()
	defer j.mu.RUnlock()
	var pending []deploymentRecord
	for _, record := range j.data {
		if len(record.ObsoleteCompose) != 0 {
			pending = append(pending, record)
		}
	}
	return pending
}

func (j *journal) store(record deploymentRecord) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	id := record.Deployment.ID
	previous, exists := j.data[id]
	j.data[id] = record
	if err := saveJSON(filepath.Join(j.root, journalName), j.data); err != nil {
		if exists {
			j.data[id] = previous
		} else {
			delete(j.data, id)
		}
		return err
	}
	return nil
}
