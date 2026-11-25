package apppackage

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type Marketplace struct {
	Name     string
	Packages []*Package
	Commit   string
	Ref      string
}

type marketplaceManifest struct {
	Name     string   `json:"name"`
	Packages []string `json:"packages"`
}

// FetchMarketplace reads regular blobs from one Git commit without checking out the repository.
func FetchMarketplace(ctx context.Context, repositoryURL, ref, configFile string) (Marketplace, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	dir, err := os.MkdirTemp("", "duckyard-marketplace-")
	if err != nil {
		return Marketplace{}, err
	}
	defer os.RemoveAll(dir)

	protocol, address, _ := strings.Cut(repositoryURL, "://")
	protocol = strings.ToLower(protocol)
	repositoryURL = protocol + "://" + address
	if configFile == "" {
		configFile = os.DevNull
	}
	env := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + configFile,
		"GIT_DIR=" + filepath.Join(dir, "git"),
		"GIT_ALLOW_PROTOCOL=" + protocol, "GIT_TERMINAL_PROMPT=0",
		"SSH_ASKPASS_REQUIRE=never",
	}
	git := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir, cmd.Env = dir, env
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.WaitDelay = 2 * time.Second
		cmd.Cancel = func() error {
			if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); !errors.Is(err, syscall.ESRCH) {
				return err
			}
			return os.ErrProcessDone
		}
		out, err := cmd.Output()
		if err == nil {
			return out, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var failed *exec.ExitError
		if errors.As(err, &failed) && (args[0] == "fetch" || args[0] == "ls-remote") {
			return nil, gitTransportError(failed.Stderr)
		}
		return nil, err
	}

	if ref != "" && ref != "HEAD" {
		refName := ref
		if !strings.HasPrefix(refName, "refs/") {
			refName = "refs/heads/" + refName
		}
		if strings.HasPrefix(ref, "+") || strings.HasPrefix(ref, "-") ||
			(!strings.HasPrefix(refName, "refs/heads/") && !strings.HasPrefix(refName, "refs/tags/")) {
			return Marketplace{}, fmt.Errorf("invalid Git ref %q", ref)
		}
		if _, err := git("check-ref-format", refName); err != nil {
			return Marketplace{}, fmt.Errorf("check Git ref %q: %w", ref, err)
		}
	}
	if protocol == "ssh" {
		command, err := git("config", "--global", "--includes", "--get", "core.sshCommand")
		if err != nil || len(bytes.TrimSpace(command)) == 0 {
			return Marketplace{}, errors.New("SSH requires core.sshCommand in the Server's Marketplace Git configuration")
		}
	}

	fetchRef := ref
	if fetchRef == "" {
		fetchRef = "HEAD"
	}
	objectFormat := gitObjectFormat(fetchRef)
	if objectFormat == "" {
		names := []string{fetchRef}
		if fetchRef != "HEAD" && !strings.HasPrefix(fetchRef, "refs/") {
			names = []string{"refs/heads/" + fetchRef, "refs/tags/" + fetchRef}
		}
		refs, err := git(append([]string{"ls-remote", "--", repositoryURL}, names...)...)
		if err != nil {
			return Marketplace{}, fmt.Errorf("resolve Git ref %q: %w", fetchRef, err)
		}
		matched := ""
		for _, line := range strings.Split(string(refs), "\n") {
			id, name, _ := strings.Cut(line, "\t")
			if !slices.Contains(names, name) {
				continue
			}
			if matched != "" {
				return Marketplace{}, fmt.Errorf("Git ref %q is ambiguous. Use %q or %q", ref, matched, name)
			}
			matched, objectFormat = name, gitObjectFormat(id)
		}
		if matched == "" {
			return Marketplace{}, fmt.Errorf("the repository does not have Git ref %q", fetchRef)
		}
		if objectFormat == "" {
			return Marketplace{}, fmt.Errorf("Git ref %q uses an unsupported object format", matched)
		}
		fetchRef = matched
		if ref != "" {
			ref = matched
		}
	}
	if _, err := git("init", "--bare", "--quiet", "--template=", "--object-format="+objectFormat); err != nil {
		return Marketplace{}, fmt.Errorf("initialize Git repository: %w", err)
	}
	if _, err := git("fetch", "--quiet", "--depth=1", "--no-tags", "--no-recurse-submodules", "--", repositoryURL, fetchRef); err != nil {
		return Marketplace{}, fmt.Errorf("fetch Git ref %q: %w", fetchRef, err)
	}
	out, err := git("rev-parse", "--verify", "FETCH_HEAD^{commit}")
	if err != nil {
		return Marketplace{}, fmt.Errorf("resolve Git commit: %w", err)
	}
	snapshot := Marketplace{Commit: strings.TrimSpace(string(out)), Ref: ref}
	read := func(path string) ([]byte, error) {
		out, err := git("--literal-pathspecs", "ls-tree", "-zl", "--full-tree", snapshot.Commit, "--", path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		metadata, name, _ := strings.Cut(string(out), "\t")
		fields := strings.Fields(metadata)
		if name != path+"\x00" || len(fields) != 4 ||
			(fields[0] != "100644" && fields[0] != "100755") || fields[1] != "blob" {
			return nil, fmt.Errorf("%s must be a regular file in the Git commit", path)
		}
		if size, err := strconv.ParseInt(fields[3], 10, 64); err != nil || size > MaxPackageFileBytes {
			return nil, fmt.Errorf("%s exceeds 1 MiB", path)
		}
		out, err = git("cat-file", "blob", fields[2])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		return out, nil
	}

	data, err := read("marketplace.yaml")
	if err != nil {
		return Marketplace{}, err
	}
	var manifest marketplaceManifest
	if err := decodeYAML(data, &manifest, nil); err != nil {
		return Marketplace{}, fmt.Errorf("marketplace.yaml: %w", err)
	}
	snapshot.Name = strings.TrimSpace(manifest.Name)
	if snapshot.Name == "" || len(snapshot.Name) > 128 || manifest.Packages == nil {
		return Marketplace{}, errors.New("marketplace.yaml requires a name of up to 128 bytes and a packages list")
	}
	versions := make(map[[2]string]bool)
	for _, path := range manifest.Packages {
		if path == "." || !fs.ValidPath(path) || strings.ContainsAny(path, "\\\x00") {
			return Marketplace{}, fmt.Errorf("marketplace.yaml: invalid package path %q", path)
		}
		app, err := read(path + "/app.yaml")
		if err != nil {
			return Marketplace{}, err
		}
		compose, err := read(path + "/compose.yaml")
		if err != nil {
			return Marketplace{}, err
		}
		p, err := Parse(app, compose)
		if err != nil {
			return Marketplace{}, fmt.Errorf("package %s: %w", path, err)
		}
		key := [2]string{p.Manifest.Metadata.ID, p.Manifest.Metadata.Version}
		if versions[key] {
			return Marketplace{}, fmt.Errorf("duplicate package %s %s", key[0], key[1])
		}
		versions[key] = true
		snapshot.Packages = append(snapshot.Packages, p)
	}
	return snapshot, nil
}

func gitObjectFormat(ref string) string {
	if len(ref) != 40 && len(ref) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(ref); err != nil {
		return ""
	}
	if len(ref) == 64 {
		return "sha256"
	}
	return "sha1"
}

// The remote and credential helpers can write arbitrary stderr. Return a
// diagnostic without forwarding or persisting their text.
func gitTransportError(stderr []byte) error {
	detail := strings.ToLower(string(stderr))
	switch {
	case strings.Contains(detail, "couldn't find remote ref"):
		return errors.New("the repository does not have the requested ref")
	case strings.Contains(detail, "not our ref"), strings.Contains(detail, "unadvertised object"):
		return errors.New("the repository did not serve the requested commit")
	case strings.Contains(detail, "terminal prompts disabled"), strings.Contains(detail, "authentication failed"),
		strings.Contains(detail, "permission denied"), strings.Contains(detail, "error: 401"), strings.Contains(detail, "error: 403"):
		return errors.New("Git authentication or authorization failed. Check the Server's Marketplace credentials")
	case strings.Contains(detail, "certificate"):
		return errors.New("Git could not verify the HTTPS certificate")
	case strings.Contains(detail, "host key verification failed"):
		return errors.New("Git could not verify the SSH host key")
	case strings.Contains(detail, "could not resolve host"):
		return errors.New("Git could not resolve the repository host")
	case strings.Contains(detail, "failed to connect"), strings.Contains(detail, "connection refused"):
		return errors.New("Git could not connect to the repository host")
	case strings.Contains(detail, "error: 404"), strings.Contains(detail, "not found"), strings.Contains(detail, "does not appear to be a git repository"):
		return errors.New("Git could not find the repository. Check the URL and access permissions")
	case strings.Contains(detail, "transport '") && strings.Contains(detail, "not allowed"):
		return errors.New("Git transport is not allowed for this repository URL")
	default:
		return errors.New("Git could not read the repository. Check the URL, access permissions, and Server Git configuration")
	}
}
