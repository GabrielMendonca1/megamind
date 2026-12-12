package engine

import (
	"context"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

func systemMachineName() string {
	switch runtime.GOOS {
	case "darwin":
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		for _, key := range []string{"ComputerName", "LocalHostName"} {
			out, err := exec.CommandContext(ctx, "/usr/sbin/scutil", "--get", key).Output()
			if err == nil && strings.TrimSpace(string(out)) != "" {
				return string(out)
			}
		}
		return ""
	case "windows":
		return os.Getenv("COMPUTERNAME")
	default:
		name, _ := os.Hostname()
		return name
	}
}

func deviceLabel(goos, name string) string {
	name = strings.TrimSpace(name)
	if _, err := netip.ParseAddr(name); name == "" || err == nil {
		switch goos {
		case "darwin":
			name = "Mac"
		case "windows":
			name = "Windows PC"
		case "linux":
			name = "Linux"
		default:
			name = "Computer"
		}
	}
	const suffix = " Megamind"
	runes := []rune(name)
	return string(runes[:min(len(runes), 80-len(suffix))]) + suffix
}
