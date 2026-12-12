package megamind

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

const skillExtension = "io.modelcontextprotocol/skills"

var skillName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
var errSkill = errors.New("invalid skill")

type skillFile struct {
	URI    string `json:"uri"`
	Size   int    `json:"size"`
	Digest string `json:"digest"`
}
type skillEntry struct {
	URI   string         `json:"uri"`
	Front map[string]any `json:"frontmatter"`
	Files []skillFile    `json:"resources"`
}

func skillResult(key string, v any) map[string]any {
	return map[string]any{"resultType": "complete", "ttlMs": 0, "cacheScope": "private", key: v}
}
func skillDir(data string) string {
	if dir := os.Getenv("MEGAMIND_SKILLS_DIR"); dir != "" {
		return dir
	}
	return filepath.Join(data, "skills")
}
func skillRequest(dir, method string, params json.RawMessage) (map[string]any, error) {
	var p struct{ URI, Cursor string }
	if len(params) > 0 && json.Unmarshal(params, &p) != nil || p.Cursor != "" {
		return nil, errSkill
	}
	list := method == "skills/list" || method == "resources/list"
	var wanted string
	if !list {
		u, err := url.Parse(p.URI)
		if err != nil || u.Scheme != "skill" || !skillName.MatchString(u.Host) {
			return nil, errSkill
		}
		wanted = u.Host
	}
	entries := []skillEntry{}
	resources := []map[string]any{}
	// The configured catalog itself and individual skill directories must not be links.
	st, err := os.Lstat(dir)
	if err == nil && !st.IsDir() {
		return nil, errSkill
	}
	if err != nil && !(list && errors.Is(err, fs.ErrNotExist)) {
		return nil, err
	}
	if err == nil {
		root, err := os.OpenRoot(dir)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		opened, err := root.Stat(".")
		if err != nil {
			return nil, err
		}
		if !os.SameFile(st, opened) {
			return nil, errSkill
		}
		names := []string{wanted}
		if list {
			names = nil
			ds, err := fs.ReadDir(root.FS(), ".")
			if err != nil {
				return nil, err
			}
			for _, d := range ds {
				if d.IsDir() {
					names = append(names, d.Name())
				}
			}
		}
		for _, name := range names {
			if len(name) > 64 || !skillName.MatchString(name) {
				continue
			}
			e, content, err := loadSkill(root, name, p.URI)
			if err != nil {
				if list && (errors.Is(err, errSkill) || errors.Is(err, fs.ErrNotExist)) {
					continue
				}
				return nil, err
			}
			switch method {
			case "skills/list":
				entries = append(entries, e)
			case "resources/list":
				resources = append(resources, map[string]any{"uri": e.URI, "name": name, "description": e.Front["description"], "mimeType": "text/markdown"})
			case "skills/get":
				if p.URI == e.URI {
					return skillResult("skill", e), nil
				}
			case "resources/read":
				if content != nil {
					return skillResult("contents", []any{content}), nil
				}
			}
		}
	}
	if method == "skills/list" {
		return skillResult("skills", entries), nil
	}
	if method == "resources/list" {
		return skillResult("resources", resources), nil
	}
	return nil, errSkill
}

// Read only regular files, bounded even during replacement. OpenRoot confines
// path resolution in the kernel even if a link is introduced during a walk.
func skillBytes(r *os.Root, file string, limit int64) ([]byte, error) {
	st, err := r.Lstat(filepath.FromSlash(file))
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > limit {
		return nil, errSkill
	}
	f, err := r.Open(filepath.FromSlash(file))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(st, opened) {
		return nil, errSkill
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(b)) > limit {
		return nil, errSkill
	}
	return b, err
}
func loadSkill(catalog *os.Root, name, want string) (skillEntry, map[string]any, error) {
	uri := func(file string) string { return (&url.URL{Scheme: "skill", Host: name, Path: "/" + file}).String() }
	e := skillEntry{URI: uri("SKILL.md")}
	var content map[string]any
	st, err := catalog.Lstat(name)
	if err != nil {
		return e, nil, err
	}
	if !st.IsDir() {
		return e, nil, errSkill
	}
	r, err := catalog.OpenRoot(name)
	if err != nil {
		return e, nil, err
	}
	defer r.Close()
	opened, err := r.Stat(".")
	if err != nil {
		return e, nil, err
	}
	if !os.SameFile(st, opened) {
		return e, nil, errSkill
	}
	ignored := map[string]bool{".skillignore": true}
	b, err := skillBytes(r, ".skillignore", 65536)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return e, nil, err
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			ignored[strings.TrimSuffix(line, "/")] = true
		}
	}
	remaining := int64(16 << 20)
	err = fs.WalkDir(r.FS(), ".", func(file string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ignored[file] {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() || strings.Contains(file, `\`) {
			return nil
		}
		if strings.Contains("/"+strings.ToLower(file), "/references/") {
			for _, word := range []string{"login", "credential", "secret", "password"} {
				if strings.Contains(strings.ToLower(d.Name()), word) {
					return nil
				}
			}
		}
		if !utf8.ValidString(file) || len(e.Files) >= 512 {
			return errSkill
		}
		b, err := skillBytes(r, file, min(1<<20, remaining))
		if err != nil {
			return err
		}
		remaining -= int64(len(b))
		u := uri(file)
		e.Files = append(e.Files, skillFile{u, len(b), fmt.Sprintf("sha256:%x", sha256.Sum256(b))})
		if file == "SKILL.md" {
			e.Front, err = parseSkillFront(b, name)
			if err != nil {
				return err
			}
		}
		if u == want {
			mt := mime.TypeByExtension(path.Ext(file))
			if strings.HasSuffix(file, ".md") {
				mt = "text/markdown"
			}
			content = map[string]any{"uri": u}
			if mt != "" {
				content["mimeType"] = mt
			}
			if utf8.Valid(b) && !bytes.ContainsRune(b, 0) {
				content["text"] = string(b)
			} else {
				content["blob"] = base64.StdEncoding.EncodeToString(b)
			}
		}
		return nil
	})
	if err == nil && e.Front == nil {
		err = errSkill
	}
	return e, content, err
}
func parseSkillFront(b []byte, name string) (map[string]any, error) {
	lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	if lines[0] != "---" {
		return nil, errSkill
	}
	for i, line := range lines[1:] {
		if line != "---" {
			continue
		}
		var front map[string]any
		if yaml.Unmarshal([]byte(strings.Join(lines[1:i+1], "\n")), &front) != nil || front["name"] != name {
			return nil, errSkill
		}
		desc, _ := front["description"].(string)
		if strings.TrimSpace(desc) == "" || len([]rune(desc)) > 1024 {
			return nil, errSkill
		}
		if _, err := json.Marshal(front); err != nil {
			return nil, errSkill
		}
		return front, nil
	}
	return nil, errSkill
}
