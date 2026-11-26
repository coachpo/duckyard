package apppackage

import (
	"errors"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const maxDeploymentBytes = 8 << 20

// ErrDeploymentTooLarge indicates that configuration expansion exceeds a deployment size limit.
var ErrDeploymentTooLarge = errors.New("expanded deployment exceeds 8 MiB")

// Check fields that can grow with repeated config and secret references before
// passing them to json.Marshal, which constructs the whole document in memory.
func checkExpandedSize(plan Plan, secrets map[string]string, deploymentDir string, materialized bool) error {
	remaining := maxDeploymentBytes
	for _, config := range plan.Compose.Configs {
		if !countJSONString(&remaining, config.Content, false) {
			return ErrDeploymentTooLarge
		}
	}
	for _, service := range plan.Compose.Services {
		for _, env := range service.Environment {
			value := env.SecretKey
			if env.Literal != nil {
				value = *env.Literal
			} else if materialized {
				value = secrets[env.SecretKey]
			}
			if !countJSONString(&remaining, value, materialized) {
				return ErrDeploymentTooLarge
			}
		}
		for _, args := range [][]string{service.Command, service.Entrypoint} {
			for _, arg := range args {
				if !countJSONString(&remaining, arg, materialized) {
					return ErrDeploymentTooLarge
				}
			}
		}
		if materialized {
			for _, mount := range service.Mounts {
				source := filepath.Join(deploymentDir, "data", mount.StorageID)
				if !countJSONString(&remaining, source, true) {
					return ErrDeploymentTooLarge
				}
			}
			for range service.Configs {
				source := filepath.Join(deploymentDir, configDirectory, strings.Repeat("0", 64))
				if !countJSONString(&remaining, source, true) {
					return ErrDeploymentTooLarge
				}
			}
		}
	}
	return nil
}

func countJSONString(remaining *int, value string, materialized bool) bool {
	size := len(value) + 2 // The JSON string delimiters.
	if size > *remaining {
		return false
	}
	for _, r := range value {
		switch r {
		case '$':
			if materialized {
				size++
			}
		case '"', '\\', '\b', '\f', '\n', '\r', '\t':
			size++
		case '<', '>', '&':
			size += 5
		case '\u2028', '\u2029':
			size += 3
		default:
			if r < ' ' {
				size += 5
			} else if materialized && needsYAMLEscape(r) {
				size += 6 - utf8.RuneLen(r)
			}
		}
	}
	*remaining -= size
	return *remaining >= 0
}
