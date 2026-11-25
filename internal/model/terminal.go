package model

import "regexp"

const TerminalFrameLimit = 64 << 10

var terminalContainerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func ValidTerminalContainer(id string) bool {
	return terminalContainerID.MatchString(id)
}

func ValidTerminalSize(rows, cols int) bool {
	return rows >= 2 && rows <= 1000 && cols >= 2 && cols <= 1000
}

type TerminalShell string

const TerminalShellAuto TerminalShell = "auto"

func (s TerminalShell) Paths() []string {
	switch s {
	case TerminalShellAuto:
		return []string{"/bin/sh", "/usr/bin/sh", "/bin/bash", "/usr/bin/bash", "/bin/ash", "/busybox/sh"}
	case "sh":
		return []string{"/bin/sh", "/usr/bin/sh"}
	case "bash":
		return []string{"/bin/bash", "/usr/bin/bash"}
	case "ash":
		return []string{"/bin/ash", "/busybox/sh"}
	default:
		return nil
	}
}

type TerminalTarget struct {
	ID      string `json:"id"`
	Service string `json:"service"`
	Name    string `json:"name"`
}

type TerminalRequest struct {
	ID         string         `json:"id"`
	Deployment Deployment     `json:"deployment"`
	Target     TerminalTarget `json:"target"`
	Shell      TerminalShell  `json:"shell"`
	Rows       int            `json:"rows"`
	Cols       int            `json:"cols"`
}

type TerminalControl struct {
	Type      string `json:"type"`
	Rows      int    `json:"rows,omitempty"`
	Cols      int    `json:"cols,omitempty"`
	Reason    string `json:"reason,omitempty"`
	ExitCode  *int   `json:"exitCode,omitempty"`
	ShellPath string `json:"shellPath,omitempty"`
}
