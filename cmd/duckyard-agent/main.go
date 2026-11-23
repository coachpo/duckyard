package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"duckyard/internal/agent"
)

func main() {
	hostname, err := os.Hostname()
	if err != nil {
		log.Fatal(err)
	}
	var config agent.Config
	flag.StringVar(&config.ServerURL, "server", os.Getenv("DUCKYARD_SERVER"), "Controller HTTPS URL")
	flag.StringVar(&config.CAFile, "ca", os.Getenv("DUCKYARD_CA"), "Controller CA certificate (PEM)")
	flag.StringVar(&config.StateDir, "state-dir", environment("DUCKYARD_STATE_DIR", "/var/lib/duckyard-agent"), "Private Agent state directory")
	flag.StringVar(&config.Name, "name", environment("DUCKYARD_HOST_NAME", hostname), "Host name used for enrollment")
	flag.StringVar(&config.EnrollmentToken, "enrollment-token", os.Getenv("DUCKYARD_ENROLLMENT_TOKEN"), "One-time enrollment token")
	flag.StringVar(&config.EnrollmentTokenFile, "enrollment-token-file", os.Getenv("DUCKYARD_ENROLLMENT_TOKEN_FILE"), "Read the one-time enrollment token from a file")
	flag.StringVar(&config.DockerSocket, "docker-socket", environment("DUCKYARD_DOCKER_SOCKET", "/var/run/docker.sock"), "Local Docker Engine socket path")
	interval := flag.String("heartbeat-interval", environment("DUCKYARD_HEARTBEAT_INTERVAL", "10s"), "Interval between Host heartbeat reports, such as 10s")
	flag.Parse()
	config.HeartbeatInterval, err = time.ParseDuration(*interval)
	if err != nil {
		log.Fatal("heartbeat-interval must be a duration such as 10s")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := agent.Run(ctx, config); err != nil {
		fmt.Fprintln(os.Stderr, "duckyard-agent:", err)
		os.Exit(1)
	}
}

func environment(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
