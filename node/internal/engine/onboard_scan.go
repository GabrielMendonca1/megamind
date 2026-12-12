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

func readOnboardPath(fsys OnboardFS, folder string) (localRepo, bool) {
	r := localRepo{folder: folder}
	r.stamp.info, _ = fsys.Lstat(folder)
	if r.stamp.info == nil || !r.stamp.info.IsDir() {
		return r, false
	}
	git := filepath.Join(folder, ".git")
	info, err := fsys.Lstat(git)
	if err != nil {
		return r, !errors.Is(err, fs.ErrNotExist)
	}
	// Linked worktrees (and redirected Git directories) are not scanned.
	if !info.IsDir() {
		return r, true
	}
	r.stamp.repo = true
	r.stamp.head, _ = fsys.Lstat(filepath.Join(git, "HEAD"))
	cfg := filepath.Join(git, "config")
	if fi, err := fsys.Lstat(cfg); err == nil && fi.Mode().IsRegular() {
		if f, err := fsys.Open(cfg); err == nil {
			data, err := io.ReadAll(io.LimitReader(f, onboardConfigLimit+1))
			f.Close()
			if err == nil {
				r.stamp.config = sha256.Sum256(data)
				if len(data) <= onboardConfigLimit {
					r.keys = onboardRemotes(data)
				}
			}
		}
	}
	return r, false
}

var onboardRepoKey = regexp.MustCompile(`^[a-z0-9.-]+(/[a-z0-9._-]+){2}$`)

// normalizeRepoKey mirrors omniNormalizeRepoKey on the hub.
func normalizeRepoKey(s string) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), `\`, "/")
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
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
		for _, r := range strings.TrimSpace(v) {
			if escaped {
				if r != '\\' && r != '"' {
					value.WriteRune('\\')
				}
				value.WriteRune(r)
				escaped = false
				continue
			}
			if r == '\\' {
				escaped = true
				continue
			}
			if r == '"' {
				quoted = !quoted
				continue
			}
			if !quoted && (r == '#' || r == ';') {
				break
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
	dirs     int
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
	repos := make(map[string]localRepo, len(s.repos))
	for _, r := range s.repos {
		repos[r.folder] = r
	}
	return repos, s.partial
}

func (s *onboardScan) stopped(ctx context.Context) bool {
	if ctx.Err() != nil || !s.now().Before(s.deadline) {
		s.partial = true
	}
	return s.partial
}

func skipOnboard(path, home string) bool {
	if within(path, filepath.Join(string(filepath.Separator), "Volumes")) || within(path, filepath.Join(home, "Library")) {
		return true
	}
	relative := strings.TrimPrefix(path, filepath.VolumeName(path))
	insideProfile := within(path, home)
	if insideProfile {
		if samePath(path, home) {
			return false
		}
		relative, _ = filepath.Rel(home, path)
	}
	for component := range strings.SplitSeq(relative, string(filepath.Separator)) {
		lower := strings.ToLower(component)
		if runtime.GOOS == "windows" && insideProfile && (lower == "appdata" || strings.HasPrefix(lower, "onedrive")) {
			return true
		}
		switch lower {
		case "node_modules", "vendor":
			return true
		case "$recycle.bin":
			if runtime.GOOS == "windows" {
				return true
			}
		}
		if strings.HasPrefix(component, ".") {
			return true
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
	if !ok {
		if s.dirs >= onboardDirLimit {
			s.partial = true
			return
		}
		s.dirs++
	}
	s.visited[key] = depth
	r, skip := readOnboardPath(s.fs, path)
	if r.stamp.repo {
		if _, seen := s.repos[key]; !seen {
			s.repos[key] = r
		}
		if path != s.home {
			return
		}
	}
	if skip || depth == 0 || r.stamp.info == nil || !r.stamp.info.IsDir() {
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
