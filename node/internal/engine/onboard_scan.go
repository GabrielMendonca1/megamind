package engine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// OnboardFS is the planner filesystem, with native paths. Tests can also
// override Volume(path) (string, error) and Rename(from, to) error.
type OnboardFS interface {
	Lstat(string) (fs.FileInfo, error)
	Open(string) (fs.File, error)
}

type onboardOS struct{}

func (onboardOS) Lstat(p string) (fs.FileInfo, error) { return os.Lstat(p) }
func (onboardOS) Open(p string) (fs.File, error)      { return os.Open(p) }

const onboardDirLimit = 20_000
const onboardScanTime = 10 * time.Second
const onboardConfigLimit = 256 << 10

type diskStamp struct {
	info   fs.FileInfo
	head   fs.FileInfo
	config [32]byte
	repo   bool
}

func sameDiskInfo(a, b fs.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.Mode() == b.Mode() && a.ModTime().Equal(b.ModTime()) && a.Size() == b.Size()
}
func (a diskStamp) equal(b diskStamp) bool {
	return a.repo == b.repo && a.config == b.config && sameDiskInfo(a.info, b.info) && sameDiskInfo(a.head, b.head)
}

type localRepo struct {
	folder string
	keys   []string
	stamp  diskStamp
}

// Only the scan parses remotes. Stale-plan checks need the same bounded
// config digest, even when the file is too large to use for matching.
func readOnboardPath(fsys OnboardFS, folder string) (stamp diskStamp, config []byte, skip bool) {
	stamp.info, _ = fsys.Lstat(folder)
	if stamp.info == nil || !stamp.info.IsDir() {
		return stamp, nil, true
	}
	git := filepath.Join(folder, ".git")
	info, err := fsys.Lstat(git)
	if err != nil {
		return stamp, nil, !errors.Is(err, fs.ErrNotExist)
	}
	// Linked worktrees (and redirected Git directories) are not scanned.
	if !info.IsDir() {
		return stamp, nil, true
	}
	stamp.repo = true
	stamp.head, _ = fsys.Lstat(filepath.Join(git, "HEAD"))
	cfg := filepath.Join(git, "config")
	if fi, err := fsys.Lstat(cfg); err != nil || !fi.Mode().IsRegular() {
		return stamp, nil, false
	}
	f, err := fsys.Open(cfg)
	if err != nil {
		return stamp, nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, onboardConfigLimit+1))
	if err != nil {
		return stamp, nil, false
	}
	stamp.config = sha256.Sum256(data)
	if len(data) > onboardConfigLimit {
		return stamp, nil, false
	}
	return stamp, data, false
}

var onboardRepoKey = regexp.MustCompile(`^[a-z0-9.-]+(/[a-z0-9._-]+){2}$`)

// normalizeRepoKey mirrors omniNormalizeRepoKey on the hub.
func normalizeRepoKey(s string) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), `\`, "/")
	if _, rest, ok := strings.Cut(s, "://"); ok {
		s = rest
	}
	if at := strings.LastIndex(s, "@"); at >= 0 && !strings.Contains(s[:at], "/") {
		s = s[at+1:]
	}
	s = strings.Replace(s, ":", "/", 1)
	s = strings.ToLower(strings.TrimSuffix(strings.Trim(s, "/"), ".git"))
	for strings.Contains(s, "//") {
		s = strings.ReplaceAll(s, "//", "/")
	}
	if len(s) > 200 || !onboardRepoKey.MatchString(s) {
		return ""
	}
	return s
}

// Parse only remote URL values. Includes and command-valued settings are ignored.
func onboardRemotes(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	var keys []string
	inRemote := false
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 4096), onboardConfigLimit)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		for strings.HasSuffix(line, `\`) && sc.Scan() {
			line = strings.TrimSuffix(line, `\`) + sc.Text()
		}
		if strings.HasPrefix(line, "[") {
			section, _, _ := strings.Cut(line[1:], " ")
			section, _, _ = strings.Cut(section, "\t")
			inRemote = strings.EqualFold(section, "remote") || strings.HasPrefix(strings.ToLower(section), "remote.")
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !inRemote || !ok || !strings.EqualFold(strings.TrimSpace(k), "url") {
			continue
		}
		var value strings.Builder
		quoted, escaped := false, false
	url:
		for _, r := range strings.TrimSpace(v) {
			switch {
			case escaped:
				if r != '\\' && r != '"' {
					value.WriteRune('\\')
				}
				escaped = false
			case r == '\\':
				escaped = true
				continue
			case r == '"':
				quoted = !quoted
				continue
			case !quoted && (r == '#' || r == ';'):
				break url
			}
			value.WriteRune(r)
		}
		if !quoted && !escaped {
			if key := normalizeRepoKey(value.String()); key != "" {
				keys = append(keys, key)
			}
		}
	}
	return keys
}

type onboardScan struct {
	fs       OnboardFS
	now      func() time.Time
	deadline time.Time
	home     string
	visited  map[string]int
	repos    map[string]localRepo // keyed by platform path equivalence
	partial  bool
}

func scanOnboard(ctx context.Context, fsys OnboardFS, now func() time.Time, home string, mapped, extra []string) (map[string]localRepo, bool) {
	s := onboardScan{fs: fsys, now: now, deadline: now().Add(onboardScanTime), home: home, visited: map[string]int{}, repos: map[string]localRepo{}}
	for _, root := range mapped {
		s.walk(ctx, root, 0)
	}
	s.walk(ctx, home, 4)
	for _, root := range extra {
		s.walk(ctx, root, -1)
	}
	return s.repos, s.partial
}

func (s *onboardScan) stopped(ctx context.Context) bool {
	if ctx.Err() != nil || !s.now().Before(s.deadline) {
		s.partial = true
	}
	return s.partial
}

func skipOnboard(path, home string) bool {
	// Roots are canonical and children come from filepath.Join. Compare the
	// first component instead of walking every ancestor for each exclusion.
	const sep = string(filepath.Separator)
	first, _, _ := strings.Cut(strings.TrimPrefix(path, sep), sep)
	if samePath(first, "Volumes") {
		return true
	}
	relative := strings.TrimPrefix(path, filepath.VolumeName(path))
	insideProfile := within(path, home)
	if insideProfile {
		if samePath(path, home) {
			return false
		}
		relative, _ = filepath.Rel(home, path)
		first, _, _ := strings.Cut(relative, sep)
		if samePath(first, "Library") {
			return true
		}
	}
	for component := range strings.SplitSeq(relative, sep) {
		lower := strings.ToLower(component)
		if lower == "node_modules" || lower == "vendor" || strings.HasPrefix(component, ".") {
			return true
		}
		if runtime.GOOS == "windows" {
			if lower == "$recycle.bin" || insideProfile && (lower == "appdata" || strings.HasPrefix(lower, "onedrive")) {
				return true
			}
		}
	}
	return false
}

func (s *onboardScan) walk(ctx context.Context, path string, depth int) {
	if path == "" || s.stopped(ctx) || skipOnboard(path, s.home) {
		return
	}
	key := onboardPathKey(path)
	prior, ok := s.visited[key]
	if ok && (prior == -1 || (depth >= 0 && prior >= depth)) {
		return
	}
	if !ok && len(s.visited) >= onboardDirLimit {
		s.partial = true
		return
	}
	s.visited[key] = depth
	stamp, config, skip := readOnboardPath(s.fs, path)
	if stamp.repo {
		if _, seen := s.repos[key]; !seen {
			s.repos[key] = localRepo{folder: path, keys: onboardRemotes(config), stamp: stamp}
		}
		if path != s.home {
			return
		}
	}
	if skip || depth == 0 {
		return
	}
	f, err := s.fs.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	dir, ok := f.(fs.ReadDirFile)
	if !ok {
		return
	}
	if depth > 0 {
		depth--
	}
	for !s.stopped(ctx) {
		entries, err := dir.ReadDir(128)
		for _, entry := range entries {
			if entry.IsDir() {
				s.walk(ctx, filepath.Join(path, entry.Name()), depth)
			}
			if s.partial {
				return
			}
		}
		if err != nil || len(entries) == 0 {
			return
		}
	}
}

func onboardPathKey(path string) string {
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(path)
	}
	return path
}
