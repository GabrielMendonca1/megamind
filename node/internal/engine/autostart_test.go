package engine

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"unicode/utf16"
)

func TestDetectAutostart(t *testing.T) {
	home := t.TempDir()
	getHome := func() (string, error) { return home, nil }
	got := detectAutostart("darwin", getHome, func(path string) ([]byte, error) {
		if want := filepath.Join(home, "Library", "LaunchAgents", "br.com.ogtecnologia.megamind.mm.plist"); path != want {
			t.Fatalf("plist path = %q", path)
		}
		return []byte(`<plist><dict><key>Label</key><string>fixture</string><key>ProgramArguments</key><array><string>/Test Path/mm &amp; helper</string><string>daemon</string></array></dict></plist>`), nil
	}, nil)
	if got != (AutostartView{"launchagent", "br.com.ogtecnologia.megamind.mm", "/Test Path/mm & helper"}) {
		t.Fatalf("plist: %+v", got)
	}
	// As node/install/install.sh writes it (review-test.sh has the same line).
	got = detectAutostart("linux", getHome, func(path string) ([]byte, error) {
		if want := filepath.Join(home, ".config", "systemd", "user", "megamind-mm.service"); path != want {
			t.Fatalf("unit path = %q", path)
		}
		return []byte("[Service]\nExecStart=\"/home/a \\\"b\\\" 5%% $$c/.local/bin/mm\" daemon\nRestart=always\n"), nil
	}, nil)
	if got != (AutostartView{"systemd", "megamind-mm.service", `/home/a "b" 5% $c/.local/bin/mm`}) {
		t.Fatalf("unit: %+v", got)
	}
	const program = `C:\Windows\System32\wscript.exe`
	for _, want := range []string{"scheduled_task", "run_key", "none"} {
		t.Run(want, func(t *testing.T) {
			var calls []string
			got := detectAutostart("windows", nil, nil, func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("unbounded query")
				}
				calls = append(calls, name)
				switch name {
				case "schtasks.exe":
					if !slices.Equal(args, []string{"/Query", "/TN", "Megamind mm", "/XML"}) {
						t.Fatalf("schtasks args = %v", args)
					}
					if want == "scheduled_task" {
						b := []byte{0xff, 0xfe}
						for _, r := range utf16.Encode([]rune(`<?xml version="1.0" encoding="UTF-16"?><Task xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task"><Actions><Exec><Command>` + program + `</Command></Exec></Actions></Task>`)) {
							b = binary.LittleEndian.AppendUint16(b, r)
						}
						return b, nil
					}
				case "reg.exe":
					if !slices.Equal(args, []string{"query", `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`, "/v", "Megamind mm"}) {
						t.Fatalf("reg args = %v", args)
					}
					if want == "run_key" {
						return []byte("    Megamind mm    REG_SZ    \"" + program + "\" //B \"C:\\Test Path\\launcher.vbs\"\r\n"), nil
					}
				default:
					t.Fatalf("unexpected program %s", name)
				}
				return nil, os.ErrNotExist
			})
			if want == "none" {
				if got != (AutostartView{Kind: "none"}) {
					t.Fatal(got)
				}
			} else if got != (AutostartView{want, "Megamind mm", program}) {
				t.Fatal(got)
			}
			if want == "scheduled_task" && len(calls) != 1 || want != "scheduled_task" && len(calls) != 2 {
				t.Fatal(calls)
			}
		})
	}
}
