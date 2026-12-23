package update

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"megamind/node/internal/fsx"
	"megamind/node/release"
)

// Timing is the update schedule. Production: check soon after start, then
// hourly with jitter; a new version commits after a minute of good health.
type Timing struct {
	First, Every, Jitter, Probation time.Duration
}

var productionTiming = Timing{First: 2 * time.Minute, Every: time.Hour, Jitter: 10 * time.Minute, Probation: time.Minute}

// Config is the update setup of this build.
type Config struct {
	Source Source
	Timing Timing
	// AnyPath allows updating a binary outside the installers' location
	// (test builds only).
	AnyPath bool
	// Unhealthy makes the health check fail for a version (test builds only).
	Unhealthy string
}

// Configured returns the update setup for a build of channel, or ok=false
// where mm never updates itself: development builds (no channel) and
// platforms without release binaries. Production builds update only from
// the origin and under the key in node/release, whichever server installed
// them; the testing channel only from a loopback stand-in (testing tag).
func Configured(channel string) (Config, bool) {
	var c Config
	switch channel {
	case "production":
		c = Config{Source: Source{Origin: release.Origin(), Key: ReleaseKey(), Channel: channel}, Timing: productionTiming}
	case "testing":
		var ok bool
		if c, ok = testConfig(); !ok {
			return Config{}, false
		}
	default:
		return Config{}, false
	}
	c.Source.GOOS, c.Source.GOARCH = runtime.GOOS, runtime.GOARCH
	if Asset(c.Source.GOOS, c.Source.GOARCH) == "" {
		return Config{}, false
	}
	return c, true
}

// InstalledPath is where install.sh and install.ps1 put mm: the one binary
// that updates itself. A copy elsewhere (a Desktop bundle, a build tree) is
// left alone, since replacing it could break a signed app bundle.
func InstalledPath() (string, error) {
	if runtime.GOOS == "windows" {
		local := os.Getenv("LOCALAPPDATA")
		if local == "" {
			return "", errors.New("LOCALAPPDATA is not set")
		}
		return filepath.Join(local, "Programs", "Megamind", "mm.exe"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "bin", "mm"), nil
}

// Executable returns this process's binary if it may update itself.
func (c Config) Executable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return "", err
	}
	if c.AnyPath {
		return exe, nil
	}
	want, err := InstalledPath()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(want); err == nil {
		want = resolved
	}
	if !sameFile(exe, want) {
		return "", errors.New("mm runs from " + exe + ", not from the installed " + want + "; it does not update itself there")
	}
	return exe, nil
}

func sameFile(a, b string) bool {
	x, err1 := os.Stat(a)
	y, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}

// WriteMarker saves the marker atomically (0600).
func WriteMarker(path string, m Marker) error {
	if m == (Marker{}) {
		if err := fsx.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return fsx.WriteFile(path, raw)
}
