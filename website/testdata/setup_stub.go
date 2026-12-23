// Local stand-ins for curl, uname, git, mm, agent and the Desktop executable.
// No network, credentials, system installers or user configuration: every
// state lives in MM_FIXTURE_DIR, a temporary profile created by the test.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func read(home, name, fallback string) string {
	raw, err := os.ReadFile(filepath.Join(home, name))
	if err != nil {
		return fallback
	}
	return strings.TrimSpace(string(raw))
}

func main() {
	home := os.Getenv("MM_FIXTURE_DIR")
	if home == "" {
		panic("no fixture")
	}
	name := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	trace, err := os.OpenFile(filepath.Join(home, "trace"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	must(err)
	defer trace.Close()
	args := os.Args[1:]
	switch name {
	case "curl":
		src, dst := args[len(args)-3], args[len(args)-1]
		part := strings.TrimSuffix(filepath.Base(dst), filepath.Ext(dst))
		part = strings.TrimSuffix(part, ".tar")
		if !strings.HasPrefix(src, "https://control.test/") && !strings.HasPrefix(src, "https://github.com/GabrielMendonca1/agent/releases/download/v1.0.4/") && src != "https://github.com/GabrielMendonca1/megamind/releases/latest/download/latest" {
			fmt.Fprintln(trace, "download refused", src)
			os.Exit(22)
		}
		fmt.Fprintln(trace, "download", part)
		if os.Getenv("MM_FIXTURE_OFFLINE") == part {
			os.Exit(7)
		}
		data, err := os.ReadFile(filepath.Join(home, "serve", filepath.Base(dst)))
		must(err)
		if os.Getenv("MM_FIXTURE_CORRUPT") == part {
			data = append(data, ' ')
		}
		must(os.WriteFile(dst, data, 0600))
		// Another updater finishes while the assistant downloads its bootstrap.
		if part == os.Getenv("MM_FIXTURE_CONCURRENT") {
			switch part {
			case "mm":
				must(os.WriteFile(filepath.Join(home, "mm-version"), []byte("0.9.0"), 0600))
			case "agent":
				must(os.WriteFile(filepath.Join(home, "agent-status"), []byte("Release: v1.5.0 (assetId newer, repo GabrielMendonca1/agent)"), 0600))
			}
		}
	case "uname":
		if len(args) > 0 && args[0] == "-m" {
			fmt.Println(os.Getenv("MM_FIXTURE_UNAME_M"))
		} else {
			fmt.Println("Darwin")
		}
	case "git":
		fmt.Println("git version fixture")
	case "Megamind", "herdr-app":
		// A running Desktop: stays alive until the test stops it.
		time.Sleep(2 * time.Minute)
	case "mm":
		fmt.Fprintln(trace, "mm", strings.Join(args, " "))
		switch args[0] {
		case "version":
			fmt.Println(read(home, "mm-version", "0.3.7"))
		case "status":
			_, err := os.Stat(filepath.Join(home, "signed"))
			fmt.Printf(`{"daemon":%s,"status":{"version":"0.3.7","site":%q,"signed_in":%t,"account":{"id":%q,"email":"pessoa@example.test","name":"Pessoa"},"login":{"state":"idle"},"companies":0}}`,
				read(home, "daemon", "true"), read(home, "site", "https://control.test"), err == nil, read(home, "account", "acct-1"))
		case "login":
			must(os.WriteFile(filepath.Join(home, "signed"), nil, 0600))
		case "companies":
			fmt.Println(read(home, "companies.json", "[]"))
		default:
			panic("unexpected mm command")
		}
	case "agent":
		fmt.Fprintln(trace, "agent", strings.Join(args, " "))
		if len(args) != 1 || args[0] != "overlay-status" {
			panic("unexpected agent command")
		}
		fmt.Println("Agent overlay status")
		fmt.Println(read(home, "agent-status", "Release: unknown (local install or unrecorded release)"))
	default:
		fmt.Fprintln(trace, "unexpected", name)
		os.Exit(99)
	}
}
