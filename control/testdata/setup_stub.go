// Local stand-ins for curl, mm, git, tar and agent. No network, credentials,
// desktop processes, system installers or user configuration in the smoke test.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func must(err error) {
	if err != nil {
		panic(err)
	}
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
	switch name {
	case "curl":
		args := os.Args
		src, dst := args[len(args)-3], args[len(args)-1]
		part := strings.TrimSuffix(filepath.Base(dst), filepath.Ext(dst))
		if !strings.HasPrefix(src, "https://control.test/") && !strings.HasPrefix(src, "https://github.com/GabrielMendonca1/agent/releases/download/") {
			panic("unexpected origin")
		}
		fmt.Fprintln(trace, "download", part)
		data, err := os.ReadFile(filepath.Join(home, filepath.Base(dst)))
		must(err)
		if os.Getenv("MM_FIXTURE_CORRUPT") == part {
			data = append(data, ' ')
		}
		must(os.WriteFile(dst, data, 0600))
	case "mm":
		fmt.Fprintln(trace, strings.Join(os.Args[1:], " "))
		switch os.Args[1] {
		case "status":
			_, err := os.Stat(filepath.Join(home, "signed"))
			site := "https://control.test"
			if os.Getenv("MM_FIXTURE_OTHER") != "" {
				site = "https://other.test"
			}
			fmt.Printf(`{"daemon":true,"status":{"signed_in":%t,"site":%q}}`, err == nil, site)
		case "login":
			must(os.WriteFile(filepath.Join(home, "signed"), nil, 0600))
		case "companies":
			fmt.Println("example")
		default:
			panic("unexpected mm command")
		}
	default:
		panic("unexpected command: " + name)
	}
}
