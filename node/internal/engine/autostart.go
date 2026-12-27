package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

const (
	macAgentName    = "br.com.ogtecnologia.megamind.mm"
	linuxUnitName   = "megamind-mm.service"
	windowsTaskName = "Megamind mm"
	windowsRunKey   = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`
	autostartTTL    = 5 * time.Second
	autostartLimit  = 256 << 10
)

type AutostartView struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Program string `json:"program"`
}

type autostartCache struct {
	mu      sync.Mutex
	expires time.Time
	value   AutostartView
}

func (e *Engine) autostartView() AutostartView {
	c := &e.autostart
	c.mu.Lock()
	defer c.mu.Unlock()
	if !time.Now().Before(c.expires) {
		c.value = AutostartView{Kind: "none"}
		if e.opt.ReadAutostart != nil {
			c.value = e.opt.ReadAutostart()
		} else {
			c.value = detectAutostart(runtime.GOOS, os.UserHomeDir, readAutostartFile, runAutostartQuery)
		}
		c.expires = time.Now().Add(autostartTTL)
	}
	return c.value
}

func detectAutostart(goos string, home func() (string, error), read func(string) ([]byte, error), run func(context.Context, string, ...string) ([]byte, error)) AutostartView {
	switch goos {
	case "darwin":
		if dir, err := home(); err == nil && dir != "" {
			if b, err := read(filepath.Join(dir, "Library", "LaunchAgents", macAgentName+".plist")); err == nil {
				if program := launchAgentProgram(b); program != "" {
					return AutostartView{"launchagent", macAgentName, program}
				}
			}
		}
	case "linux":
		if dir, err := home(); err == nil && dir != "" {
			if b, err := read(filepath.Join(dir, ".config", "systemd", "user", linuxUnitName)); err == nil {
				if program := unitProgram(b); program != "" {
					return AutostartView{"systemd", linuxUnitName, program}
				}
			}
		}
	case "windows":
		query := func(name string, args ...string) ([]byte, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
			defer cancel()
			b, err := run(ctx, name, args...)
			return windowsQueryText(b), err
		}
		if b, err := query("schtasks.exe", "/Query", "/TN", windowsTaskName, "/XML"); err == nil {
			var task struct {
				XMLName  xml.Name `xml:"Task"`
				Commands []string `xml:"Actions>Exec>Command"`
			}
			if xml.NewDecoder(bytes.NewReader(b)).Decode(&task) == nil {
				for _, cmd := range task.Commands {
					if cmd = strings.Trim(strings.TrimSpace(cmd), `"`); cmd != "" {
						return AutostartView{"scheduled_task", windowsTaskName, cmd}
					}
				}
			}
		}
		if b, err := query("reg.exe", "query", windowsRunKey, "/v", windowsTaskName); err == nil {
			if program := runKeyProgram(string(b)); program != "" {
				return AutostartView{"run_key", windowsTaskName, program}
			}
		}
	}
	return AutostartView{Kind: "none"}
}

func launchAgentProgram(b []byte) string {
	var plist struct {
		XMLName xml.Name `xml:"plist"`
		Dict    struct {
			Entries []struct {
				XMLName xml.Name
				Text    string   `xml:",chardata"`
				Values  []string `xml:"string"`
			} `xml:",any"`
		} `xml:"dict"`
	}
	if xml.Unmarshal(b, &plist) != nil {
		return ""
	}
	for i, k := range plist.Dict.Entries {
		if k.XMLName.Local == "key" && k.Text == "ProgramArguments" && i+1 < len(plist.Dict.Entries) {
			v := plist.Dict.Entries[i+1]
			if v.XMLName.Local == "array" && len(v.Values) > 0 {
				return v.Values[0]
			}
		}
	}
	return ""
}

// unitProgram reads ExecStart as install.sh writes it: the program in quotes.
func unitProgram(b []byte) string {
	for line := range strings.Lines(string(b)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "ExecStart="); ok {
			if quoted, ok := strings.CutSuffix(v, " daemon"); ok {
				v = quoted
			}
			v = strings.TrimSuffix(strings.TrimPrefix(v, `"`), `"`)
			return strings.NewReplacer(`\\`, `\`, `\"`, `"`, "%%", "%", "$$", "$").Replace(v)
		}
	}
	return ""
}

func runKeyProgram(text string) string {
	for line := range strings.SplitSeq(text, "\n") {
		name, rest, ok := strings.Cut(strings.TrimSpace(line), windowsTaskName)
		if !ok || name != "" || len(rest) == 0 || (rest[0] != ' ' && rest[0] != '\t') {
			continue
		}
		rest = strings.TrimSpace(rest)
		typ, command, _ := strings.Cut(rest, " ")
		if i := strings.IndexAny(rest, " \t"); i >= 0 {
			typ, command = rest[:i], rest[i:]
		}
		if typ != "REG_SZ" && typ != "REG_EXPAND_SZ" {
			continue
		}
		command = strings.TrimSpace(command)
		if tail, ok := strings.CutPrefix(command, `"`); ok {
			if program, _, ok := strings.Cut(tail, `"`); ok {
				return program
			}
			return ""
		}
		if i := strings.IndexAny(command, " \t"); i >= 0 {
			return command[:i]
		}
		return command
	}
	return ""
}

func windowsQueryText(b []byte) []byte {
	// schtasks /XML may use UTF-16LE. Make its declaration agree with the decoded bytes.
	if len(b) >= 2 && ((b[0] == 0xff && b[1] == 0xfe) || b[1] == 0) {
		if b[0] == 0xff {
			b = b[2:]
		}
		u := make([]uint16, len(b)/2)
		for i := range u {
			u[i] = binary.LittleEndian.Uint16(b[i*2:])
		}
		b = []byte(string(utf16.Decode(u)))
	}
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	if bytes.HasPrefix(b, []byte("<?xml")) {
		if i := bytes.Index(b, []byte("?>")); i >= 0 {
			b = b[i+2:]
		}
	}
	return b
}

func readAutostartFile(path string) ([]byte, error) {
	// A LaunchAgent is a regular file. Reject other file types before reading.
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > autostartLimit {
		return nil, os.ErrInvalid
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, autostartLimit))
}

type autostartOutput struct{ bytes.Buffer }

func (b *autostartOutput) Write(p []byte) (int, error) {
	if len(p) > autostartLimit-b.Len() {
		return 0, os.ErrInvalid
	}
	return b.Buffer.Write(p)
}

func runAutostartQuery(ctx context.Context, name string, args ...string) ([]byte, error) {
	root := os.Getenv("SystemRoot")
	if !filepath.IsAbs(root) {
		return nil, os.ErrInvalid
	}
	cmd := exec.CommandContext(ctx, filepath.Join(root, "System32", name), args...)
	cmd.WaitDelay = 50 * time.Millisecond
	var b autostartOutput
	cmd.Stdout = &b
	err := cmd.Run()
	return b.Bytes(), err
}
