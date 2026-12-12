package apppackage

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path"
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

const marketplaceIndex = "marketplace.yaml"

// Problem is one reason a marketplace cannot be imported. Path names the
// index, a package directory, or a file inside the marketplace.
type Problem struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

func (p Problem) Error() string { return p.Path + ": " + p.Message }

// Problems lists every invalid entry found in one marketplace snapshot.
type Problems []Problem

func (p Problems) Error() string {
	messages := make([]string, len(p))
	for i, problem := range p {
		messages[i] = problem.Error()
	}
	return strings.Join(messages, "; ")
}

// RepositoryProtocol returns the Git transport for a Marketplace address: an
// https://, ssh://, or absolute file:/// URL, or the SSH form user@host:path.
// It rejects addresses that carry a password, a query, or a fragment.
func RepositoryProtocol(address string) (string, bool) {
	if strings.ContainsAny(address, "?#") {
		return "", false
	}
	if !strings.Contains(address, "://") {
		// Git reads host:path as SSH only when no slash precedes the colon.
		login, path, ok := strings.Cut(address, ":")
		user, host, hasUser := strings.Cut(login, "@")
		return "ssh", ok && hasUser && user != "" && host != "" && path != "" && !strings.ContainsAny(login, "/") && !strings.Contains(host, "@")
	}
	u, err := url.Parse(address)
	if err != nil || u.ForceQuery {
		return "", false
	}
	switch u.Scheme {
	case "https":
		return u.Scheme, u.Hostname() != "" && u.User == nil
	case "ssh":
		_, password := u.User.Password()
		return u.Scheme, u.Hostname() != "" && !password
	case "file":
		return u.Scheme, u.Host == "" && u.User == nil && filepath.IsAbs(u.Path) && strings.HasPrefix(address, "file:///")
	default:
		return "", false
	}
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

	protocol, _ := RepositoryProtocol(repositoryURL)
	if scheme, address, ok := strings.Cut(repositoryURL, "://"); ok {
		repositoryURL = strings.ToLower(scheme) + "://" + address
	}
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
	// SSH uses the Server's own SSH environment. OpenSSH finds ~/.ssh from the
	// service user's passwd entry rather than HOME, so only the agent socket and
	// Git's SSH command overrides need to pass through.
	for _, name := range []string{"SSH_AUTH_SOCK", "GIT_SSH_COMMAND", "GIT_SSH"} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	git := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir, cmd.Env = dir, env
		// Without a controlling terminal, SSH fails instead of prompting for a
		// passphrase or an unknown host key.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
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
			// Exit status 1 rejects the name; others mean Git itself failed.
			var rejected *exec.ExitError
			if errors.As(err, &rejected) && rejected.ExitCode() == 1 {
				return Marketplace{}, fmt.Errorf("invalid Git ref %q", ref)
			}
			return Marketplace{}, fmt.Errorf("check Git ref %q: %w", ref, err)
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
	listEntry := func(name string) ([]byte, error) {
		return git("--literal-pathspecs", "ls-tree", "-zl", "--full-tree", snapshot.Commit, "--", name)
	}
	read := func(name string) ([]byte, error) {
		out, err := listEntry(name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if len(out) == 0 {
			// Git also returns no entry below a symlink or another non-tree object.
			for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
				entry, err := listEntry(parent)
				if err != nil {
					return nil, fmt.Errorf("%s: inspect parent path %q: %w", name, parent, err)
				}
				if len(entry) == 0 {
					continue
				}
				if !strings.HasPrefix(string(entry), "040000 tree ") {
					return nil, Problem{name, fmt.Sprintf("parent path %q must be a directory in the Git commit", parent)}
				}
				break
			}
			return nil, Problem{name, "not found in the Git commit"}
		}
		metadata, actualName, _ := strings.Cut(string(out), "\t")
		fields := strings.Fields(metadata)
		if actualName != name+"\x00" || len(fields) != 4 ||
			(fields[0] != "100644" && fields[0] != "100755") || fields[1] != "blob" {
			return nil, Problem{name, "must be a regular file in the Git commit"}
		}
		if size, err := strconv.ParseInt(fields[3], 10, 64); err != nil || size > MaxPackageFileBytes {
			return nil, Problem{name, "exceeds 1 MiB"}
		}
		out, err = git("cat-file", "blob", fields[2])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		return out, nil
	}
	snapshot.Name, snapshot.Packages, err = readMarketplace(read)
	if err != nil {
		return Marketplace{}, err
	}
	return snapshot, nil
}

// ValidateMarketplace checks a marketplace directory with the rules an import
// applies to a Git commit. It reads the working tree, so the result covers
// uncommitted changes and files that Git ignores.
func ValidateMarketplace(root string) error {
	// Git matches tree entries byte for byte, while a case-insensitive file
	// system also resolves other spellings. Report the spelling on disk when it
	// differs only in case. Other differences, such as Unicode normalization,
	// which Git on macOS precomposes, keep the file system's answer.
	listings := make(map[string][]string)
	caseVariant := func(dir, name string) (string, error) {
		names, ok := listings[dir]
		if !ok {
			entries, err := os.ReadDir(dir)
			if err != nil {
				return "", err
			}
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			listings[dir] = names
		}
		if slices.Contains(names, name) {
			return "", nil
		}
		for _, listed := range names {
			if strings.EqualFold(listed, name) {
				return listed, nil
			}
		}
		return "", nil
	}
	_, _, err := readMarketplace(func(name string) ([]byte, error) {
		// Like a Git tree, parents must be real directories and the file a
		// regular file; symbolic links are not followed.
		path := root
		parts := strings.Split(name, "/")
		for i, part := range parts {
			parent := path
			path = filepath.Join(path, part)
			info, err := os.Lstat(path)
			if errors.Is(err, fs.ErrNotExist) {
				return nil, Problem{name, "not found"}
			}
			if err != nil {
				return nil, err
			}
			if variant, err := caseVariant(parent, part); err != nil {
				return nil, err
			} else if variant != "" {
				return nil, Problem{name, fmt.Sprintf("not found; the directory has %q, and Git paths are case-sensitive", variant)}
			}
			last := i == len(parts)-1
			if last && !info.Mode().IsRegular() || !last && !info.IsDir() {
				return nil, Problem{name, "must be a regular file"}
			}
			if last && info.Size() > MaxPackageFileBytes {
				return nil, Problem{name, "exceeds 1 MiB"}
			}
		}
		return os.ReadFile(path)
	})
	return err
}

// readMarketplace checks the index and each package it lists on its own. It
// returns Problems when entries are invalid and any other error when a file
// cannot be read.
func readMarketplace(read func(string) ([]byte, error)) (string, []*Package, error) {
	var problem Problem
	data, err := read(marketplaceIndex)
	if errors.As(err, &problem) {
		return "", nil, Problems{problem}
	}
	if err != nil {
		return "", nil, err
	}
	var manifest marketplaceManifest
	// The JSON struct decoder folds key case, so check the original keys
	// before a second spelling can silently replace the packages list.
	checkIndex := func(value any) error {
		for _, key := range slices.Sorted(maps.Keys(value.(map[string]any))) {
			if key != "name" && key != "packages" {
				return fmt.Errorf("unknown field %q; use name and packages", key)
			}
		}
		return nil
	}
	if err := decodeYAML(data, &manifest, checkIndex); err != nil {
		return "", nil, Problems{{marketplaceIndex, err.Error()}}
	}
	name := strings.TrimSpace(manifest.Name)
	if name == "" || len(name) > 128 || manifest.Packages == nil {
		return "", nil, Problems{{marketplaceIndex, "requires a name of up to 128 bytes and a packages list"}}
	}
	var problems Problems
	var packages []*Package
	versions := make(map[[2]string]bool)
	for _, path := range manifest.Packages {
		if path == "." || !fs.ValidPath(path) || strings.ContainsAny(path, "\\\x00") {
			problems = append(problems, Problem{marketplaceIndex, fmt.Sprintf("invalid package path %q", path)})
			continue
		}
		p, err := readMarketplacePackage(read, path)
		if errors.As(err, &problem) {
			problems = append(problems, problem)
			continue
		}
		if err != nil {
			return "", nil, err
		}
		key := [2]string{p.Manifest.Metadata.ID, p.Manifest.Metadata.Version}
		if versions[key] {
			problems = append(problems, Problem{path, fmt.Sprintf("duplicate package %s %s", key[0], key[1])})
			continue
		}
		versions[key] = true
		packages = append(packages, p)
	}
	if problems != nil {
		return "", nil, problems
	}
	return name, packages, nil
}

func readMarketplacePackage(read func(string) ([]byte, error), dir string) (*Package, error) {
	app, err := read(dir + "/app.yaml")
	if err != nil {
		return nil, err
	}
	compose, err := read(dir + "/compose.yaml")
	if err != nil {
		return nil, err
	}
	p, err := Parse(app, compose)
	if err != nil {
		return nil, Problem{dir, err.Error()}
	}
	return p, nil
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
