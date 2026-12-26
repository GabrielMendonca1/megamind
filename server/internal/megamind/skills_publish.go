package megamind

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// What an owner publishes with mm goes to skills/ in the company's data, next
// to the folder an operator may have set (skills.go).

var skillsWrite sync.Mutex

// SkillRefused is why a skill was not published or removed, for the person.
type SkillRefused struct{ Code, Message string }

func (e *SkillRefused) Error() string { return e.Message }

// fromRepository: a skill in the folder the operator set changes only there.
func (c *Company) fromRepository(name string) error {
	dirs := skillDirs(c.app)
	if len(dirs) == 1 {
		return nil
	}
	if _, err := os.Lstat(filepath.Join(dirs[0], name)); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return &SkillRefused{"skill_in_repository", "The skill " + name + " comes from the company's own folder or repository. Change it there."}
}

// PublishSkill puts a whole skill in place of the one with that name, or
// changes nothing. What would not be served (skills.go) is refused, not
// dropped in silence. The caller has checked that an owner asks.
func (c *Company) PublishSkill(name string, files map[string][]byte) error {
	if len(name) > 64 || !skillName.MatchString(name) {
		return &SkillRefused{"invalid_skill", "The name of a skill has up to 64 lowercase letters, digits and hyphens."}
	}
	skillsWrite.Lock()
	defer skillsWrite.Unlock()
	if err := c.fromRepository(name); err != nil {
		return err
	}
	own := filepath.Join(c.app.DataDir(), "skills")
	if err := os.MkdirAll(own, 0o700); err != nil {
		return err
	}
	// Names with a dot are no skill's: nobody is served what is half written.
	staging, err := os.MkdirTemp(own, ".new-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	catalog, err := os.OpenRoot(staging)
	if err != nil {
		return err
	}
	defer catalog.Close()
	for _, file := range slices.Sorted(maps.Keys(files)) { // a file comes before what is under it
		if !fs.ValidPath(file) || strings.Contains(file, `\`) || hiddenPath(file) {
			return &SkillRefused{"invalid_skill", fmt.Sprintf("%q cannot be a file of a skill.", file)}
		}
		full := filepath.FromSlash(path.Join(name, file))
		if err := catalog.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			return &SkillRefused{"invalid_skill", fmt.Sprintf("%q is a file and a folder.", file)}
		}
		if err := catalog.WriteFile(full, files[file], 0o600); err != nil {
			return err
		}
	}
	entry, _, err := loadSkill(catalog, name, "")
	if errors.Is(err, errSkill) || errors.Is(err, fs.ErrNotExist) {
		return &SkillRefused{"invalid_skill", "SKILL.md needs a header with name: " + name + " and a description of up to 1024 characters. A skill has up to 512 files of 1 MiB."}
	}
	if err != nil {
		return err
	}
	served := map[string]bool{}
	for _, f := range entry.Files {
		if u, err := url.Parse(f.URI); err == nil {
			served[strings.TrimPrefix(u.Path, "/")] = true
		}
	}
	for file := range files {
		if !served[file] {
			return &SkillRefused{"invalid_skill", file + " looks like login material, which a skill never has."}
		}
	}
	place, old := filepath.Join(own, name), filepath.Join(staging, ".old")
	if err := os.Rename(place, old); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Rename(filepath.Join(staging, name), place); err != nil {
		return errors.Join(err, os.Rename(old, place))
	}
	return nil
}

func hiddenPath(file string) bool {
	return strings.HasPrefix(file, ".") || strings.Contains(file, "/.")
}

// RemoveSkill takes away a skill published with mm.
func (c *Company) RemoveSkill(name string) error {
	if len(name) > 64 || !skillName.MatchString(name) {
		return ErrNoSkill
	}
	skillsWrite.Lock()
	defer skillsWrite.Unlock()
	place := filepath.Join(c.app.DataDir(), "skills", name)
	if _, err := os.Lstat(place); errors.Is(err, fs.ErrNotExist) {
		if err := c.fromRepository(name); err != nil {
			return err
		}
		return ErrNoSkill
	} else if err != nil {
		return err
	}
	// Out of the way in one step, then deleted.
	gone, err := os.MkdirTemp(filepath.Dir(place), ".old-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(gone)
	return os.Rename(place, filepath.Join(gone, name))
}
