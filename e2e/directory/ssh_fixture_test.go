//go:build directory_e2e

// Included in the test binary of server/internal/remote by the runner's Go overlay.
package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

const fixtureLong = "exec sleep 30"
const fixtureShort = "printf directory-vm-ok"

func TestDirectorySSHTarget(t *testing.T) {
	work := os.Getenv("MM_E2E_WORK")
	if work == "" {
		t.Fatal("missing fixture directory")
	}
	ctx, stop := signal.NotifyContext(t.Context(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	key, signer := testKey(t)
	_, host := testKey(t)
	arca, _ := serveSSH(t, signer, []ssh.Signer{host}, func(command string, channel ssh.Channel) {
		// Never execute SSH input. Accept only these exact supervised commands,
		// and run their fixed payload without sudo on the local fixture.
		sendExit := func(code uint32) {
			_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{code}))
		}
		var payload, seconds string
		switch command {
		case shellCmd("sudo", "-n", "bash", "-c", vmLeaseScript, "megamind-vm", fixtureShort, "60"):
			payload, seconds = fixtureShort, "60"
		case shellCmd("sudo", "-n", "bash", "-c", vmLeaseScript, "megamind-vm", fixtureLong, "35"):
			// The marker is written by the foreground process itself.
			payload, seconds = `: > "$MM_E2E_WORK/vm-started"; `+fixtureLong, "35"
		default:
			sendExit(126)
			return
		}
		limit, cancel := context.WithTimeout(ctx, 35*time.Second)
		defer cancel()
		cmd := exec.CommandContext(limit, "bash", "-c", vmLeaseScript, "megamind-vm", payload, seconds)
		// Don't let cmd.Wait block on a read from an SSH session that
		// is waiting for us to send its exit status.
		input, lease, err := os.Pipe()
		if err != nil {
			t.Error(err)
			sendExit(1)
			return
		}
		defer input.Close()
		defer lease.Close()
		go func() {
			_, _ = io.Copy(lease, channel)
			_ = lease.Close()
		}()
		// The fixed payload output is small. Drain it locally so cancellation
		// can close the SSH channel (and the lease) without breaking Bash's
		// stderr pipe while it reports the killed child.
		var stdout, stderr bytes.Buffer
		cmd.Stdin, cmd.Stdout, cmd.Stderr = input, &stdout, &stderr
		err = cmd.Run()
		_, _ = stdout.WriteTo(channel)
		_, _ = stderr.WriteTo(channel.Stderr())
		if payload != fixtureShort {
			// Record actual process exit, not just the MCP response or socket close.
			outcome := fmt.Sprintf("not killed: %v (fixture context: %v)", cmd.ProcessState, limit.Err())
			if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 137 {
				outcome = "killed"
			}
			if writeErr := os.WriteFile(filepath.Join(work, "vm-ended"), []byte(outcome), 0600); writeErr != nil {
				t.Error(writeErr)
			}
		}
		if err != nil {
			sendExit(1)
			return
		}
		sendExit(0)
	})
	arca.KeyFile = writeKey(t, key)
	otherKey, otherSigner := testKey(t)
	omni, _ := serveSSH(t, otherSigner, []ssh.Signer{host})
	omni.KeyFile = writeKey(t, otherKey)
	vms, err := json.Marshal([]VM{
		{sshTarget: arca, ID: "app", Company: "arca-test", Label: "ARCA fixture"},
		{sshTarget: omni, ID: "app", Company: "omni-test", Label: "Omni fixture"},
	})
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println(string(vms))
	<-ctx.Done()
}
