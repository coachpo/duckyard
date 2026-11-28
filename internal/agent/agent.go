package agent

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"duckyard/internal/model"
)

const version = "0.1.0"

type Config struct {
	ServerURL           string
	CAFile              string
	StateDir            string
	Name                string
	EnrollmentToken     string
	EnrollmentTokenFile string
	DockerSocket        string
	HeartbeatInterval   time.Duration
}

func Run(ctx context.Context, config Config) error {
	if config.HeartbeatInterval <= 0 {
		return errors.New("heartbeat interval must be positive")
	}
	if !filepath.IsAbs(config.DockerSocket) {
		return errors.New("Docker socket must be an absolute local filesystem path")
	}
	if config.EnrollmentToken != "" && config.EnrollmentTokenFile != "" {
		return errors.New("choose either an enrollment token or an enrollment token file")
	}
	root, err := filepath.Abs(config.StateDir)
	if err != nil {
		return err
	}
	if err := privateDirectory(root); err != nil {
		return err
	}
	config.StateDir, err = filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	lock, err := lockDirectory(config.StateDir)
	if err != nil {
		return err
	}
	defer lock.Close()
	projects := filepath.Join(config.StateDir, "deployments")
	dockerConfig := filepath.Join(config.StateDir, "docker")
	for _, dir := range []string{projects, dockerConfig} {
		if err := privateDirectory(dir); err != nil {
			return err
		}
	}
	journal, err := openJournal(config.StateDir)
	if err != nil {
		return err
	}
	client, transport, err := newController(config)
	if err != nil {
		return err
	}
	key, err := loadOrCreateKey(config.StateDir)
	if err != nil {
		return err
	}
	id, err := client.enroll(ctx, config, key)
	transport.CloseIdleConnections()
	if err != nil {
		return err
	}
	certificate, err := tls.X509KeyPair([]byte(id.Certificate), key)
	if err != nil {
		return fmt.Errorf("load Agent identity: %w", err)
	}
	if strings.TrimSpace(id.HostID) == "" {
		return errors.New("local identity has no Host ID")
	}
	mutualTLS := transport.Clone()
	mutualTLS.TLSClientConfig.Certificates = []tls.Certificate{certificate}
	defer mutualTLS.CloseIdleConnections()
	client.client.Transport = mutualTLS
	runtime := docker{socket: config.DockerSocket, config: dockerConfig, lock: lock}
	a := &agent{
		client: client, hostID: id.HostID, store: journal,
		runtime: runtime, projects: projects,
		readMountInfo:   func() ([]byte, error) { return os.ReadFile("/proc/self/mountinfo") },
		readMountID:     directoryMountID,
		readExt4Options: ext4MountOptions,
	}
	log.Printf("Agent registered as %s", a.hostID)
	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		a.heartbeats(ctx, config)
	}()
	go func() {
		defer workers.Done()
		a.pollTerminals(ctx, runtime.openTerminal)
	}()
	a.operations(ctx)
	workers.Wait()
	return nil
}

func (a *agent) operations(ctx context.Context) {
	for _, record := range a.store.pendingCleanup() {
		if ctx.Err() != nil {
			return
		}
		a.removeObsoleteCompose(record)
	}
	delay := time.Second
	for ctx.Err() == nil {
		for _, record := range a.store.unreported() {
			a.deliver(ctx, record.Deployment.ID, record.Operation.ID, *record.Operation.Result)
		}
		if ready, _ := a.ready(ctx); !ready {
			wait(ctx, 2*time.Second)
			continue
		}
		var task model.Task
		status, err := a.client.request(ctx, http.MethodGet, "/operations/next?wait=20s&dataInheritance=true", nil, &task)
		if err != nil {
			wait(ctx, delay)
			delay = min(delay*2, 15*time.Second)
			continue
		}
		delay = time.Second
		if status == http.StatusNoContent {
			wait(ctx, time.Second)
			continue
		}
		if !taskIdentifier.MatchString(task.OperationID) {
			log.Print("Controller offered a task with an invalid operation ID")
			wait(ctx, 5*time.Second)
			continue
		}
		result, err := a.execute(ctx, task)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("could not persist execution for operation %s: %v", task.OperationID, err)
				wait(ctx, 3*time.Second)
			}
			continue
		}
		a.deliver(ctx, task.Deployment.ID, task.OperationID, result)
	}
}

func (a *agent) deliver(ctx context.Context, deploymentID, operationID string, result model.TaskResult) {
	if !a.complete(ctx, operationID, result) {
		return
	}
	record := a.store.load(deploymentID)
	if record.Operation.ID == operationID && record.Operation.Result != nil && !record.Operation.Reported {
		record.Operation.Reported = true
		if err := a.store.store(record); err != nil {
			log.Printf("could not acknowledge receipt for operation %s: %v", operationID, err)
		}
	}
}

func (a *agent) complete(ctx context.Context, id string, result model.TaskResult) bool {
	delay := time.Second
	for ctx.Err() == nil {
		status, err := a.client.request(ctx, http.MethodPost, "/operations/"+id+"/complete", result, nil)
		if err == nil {
			return true
		}
		if status == http.StatusNotFound || status == http.StatusConflict || status == http.StatusForbidden {
			log.Printf("Controller rejected completion of operation %s (HTTP %d)", id, status)
			return true
		}
		wait(ctx, delay)
		delay = min(delay*2, 15*time.Second)
	}
	return false
}
