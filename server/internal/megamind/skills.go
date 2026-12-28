package megamind

import (
	"bytes"
	"context"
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
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pocketbase/pocketbase/core"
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
	Company string         `json:"company,omitempty"`
	URI     string         `json:"uri"`
	Front   map[string]any `json:"frontmatter"`
	Files   []skillFile    `json:"resources"`
}

func skillResult(key string, v any) map[string]any {
	return map[string]any{"resultType": "complete", "ttlMs": 0, "cacheScope": "private", key: v}
}

// skillDirs are the company's skills folders: <COMPANY>_SKILLS_DIR, when there
// is one (the company's repository), and skills/ in its data, where mm publishes.
// The first with a skill serves it. No setting is shared: the skills of a
// company are for its members, so MEGAMIND_SKILLS_DIR, one folder for
// everybody, is refused by the server.
func skillDirs(app core.App) []string {
	own := filepath.Join(app.DataDir(), "skills")
	if dir := os.Getenv(ownKey(app, "SKILLS_DIR")); dir != "" {
		return []string{dir, own}
	}
	return []string{own}
}

// ErrNoSkill is the answer for a skill or file that does not exist, and for one
// the caller may not see.
var ErrNoSkill = errSkill

// Skills runs a method of the skills extension as an account, with every
// address under the company: skill://<company>/<skill>/<file>. It is the one
// place that joins a company to a skill; the personal agents and mm use it.
// conn is the agent asking, nil for the person's own mm. The membership is
// checked on every read.
func (c *Company) Skills(ctx context.Context, account string, conn *Connection, method, uri string) (map[string]any, error) {
	_, leave, ok := c.enter(ctx)
	if !ok {
		return nil, omniFail("upstream_unavailable")
	}
	defer leave()
	if conn != nil {
		_, device, f := c.connected(*conn)
		if f != nil {
			return nil, f
		}
		if !c.devices.authenticated.allow(time.Now(), []string{"mcp:" + device.Id}, []int{omniMCPRequestsPerMin}) {
			return nil, omniFail("rate_limited")
		}
		omniTouchDevice(c.app, device)
	} else if _, f := c.accountUser(account); f != nil {
		return nil, f
	}
	company := Tenant(c.app)
	if uri != "" && !strings.HasPrefix(uri, "skill://"+company+"/") {
		return nil, ErrNoSkill
	}
	result, err := serveSkills(skillDirs(c.app), company, method, uri)
	if errors.Is(err, fs.ErrNotExist) {
		err = ErrNoSkill
	}
	return result, err
}

// SkillList is the answer of a list with the entries of several companies.
func SkillList(key string, entries []any) map[string]any { return skillResult(key, entries) }

func skillRequest(dirs []string, method string, params json.RawMessage) (map[string]any, error) {
	var p struct{ URI, Cursor string }
	if len(params) > 0 && json.Unmarshal(params, &p) != nil || p.Cursor != "" {
		return nil, errSkill
	}
	return serveSkills(dirs, "", method, p.URI)
}

// The company endpoint uses skill://name/file. Account requests include
// the company before name. Build each URI once, in the caller's namespace.
func serveSkills(dirs []string, company, method, uri string) (map[string]any, error) {
	list := method == "skills/list" || method == "resources/list"
	var wanted string
	if !list {
		local := uri
		if company != "" {
			local = "skill://" + strings.TrimPrefix(uri, "skill://"+company+"/")
		}
		u, err := url.Parse(local)
		if err != nil || u.Scheme != "skill" || !skillName.MatchString(u.Host) {
			return nil, errSkill
		}
		wanted = u.Host
	}
	entries := []any{}
	seen := map[string]bool{}
	for _, dir := range dirs {
		// Neither a catalog nor a skill directory may be a link.
		st, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		root, err := skillRoot(st, dir, os.OpenRoot)
		if !list && skillMissing(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		defer root.Close() // at most the operator and published catalogs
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
			e, content, err := loadSkill(root, name, company, uri)
			if skillMissing(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if list {
				if seen[name] {
					continue
				}
				seen[name] = true
			}
			switch method {
			case "skills/list":
				entries = append(entries, e)
			case "resources/list":
				entries = append(entries, map[string]any{"uri": e.URI, "name": name, "description": e.Front["description"], "mimeType": "text/markdown"})
			case "skills/get":
				if uri == e.URI {
					return skillResult("skill", e), nil
				}
			case "resources/read":
				if content != nil {
					return skillResult("contents", []any{content}), nil
				}
			}
		}
	}
	if list {
		return SkillList(strings.TrimSuffix(method, "/list"), entries), nil
	}
	return nil, errSkill
}

func skillMissing(err error) bool {
	return errors.Is(err, errSkill) || errors.Is(err, fs.ErrNotExist)
}

// Check identity after opening so a replacement between Lstat and OpenRoot
// cannot redirect the walk.
func skillRoot(st fs.FileInfo, dir string, open func(string) (*os.Root, error)) (*os.Root, error) {
	if !st.IsDir() {
		return nil, errSkill
	}
	r, err := open(dir)
	if err != nil {
		return nil, err
	}
	opened, err := r.Stat(".")
	if err == nil && !os.SameFile(st, opened) {
		err = errSkill
	}
	if err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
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
func loadSkill(catalog *os.Root, name, company, want string) (skillEntry, map[string]any, error) {
	base := url.URL{Scheme: "skill", Host: name}
	if company != "" {
		base.Host, base.Path = company, "/"+name
	}
	uri := func(file string) string {
		u := base
		u.Path += "/" + file // literal %, # and ? in file names must be escaped
		return u.String()
	}
	e := skillEntry{Company: company, URI: uri("SKILL.md")}
	var content map[string]any
	st, err := catalog.Lstat(name)
	if err != nil {
		return e, nil, err
	}
	r, err := skillRoot(st, name, catalog.OpenRoot)
	if err != nil {
		return e, nil, err
	}
	defer r.Close()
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
			base := strings.ToLower(d.Name())
			for _, word := range []string{"login", "credential", "secret", "password"} {
				if strings.Contains(base, word) {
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
	end := slices.Index(lines[1:], "---")
	if end < 0 {
		return nil, errSkill
	}
	var front map[string]any
	if yaml.Unmarshal([]byte(strings.Join(lines[1:1+end], "\n")), &front) != nil || front["name"] != name {
		return nil, errSkill
	}
	desc, _ := front["description"].(string)
	if strings.TrimSpace(desc) == "" || utf8.RuneCountInString(desc) > 1024 {
		return nil, errSkill
	}
	if _, err := json.Marshal(front); err != nil {
		return nil, errSkill
	}
	return front, nil
}
