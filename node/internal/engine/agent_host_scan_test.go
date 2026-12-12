package engine

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"megamind/node/internal/paths"
	"megamind/node/internal/remote"
)

func TestOperatorCloseStopsScanningOnCancellationOrExpiry(t *testing.T) {
	for _, reason := range []string{"cancel", "expire"} {
		t.Run(reason, func(t *testing.T) {
			layout := paths.New(t.TempDir())
			h := &Headless{Layout: layout}
			e, err := New(Options{Layout: layout, Launcher: h, Hostname: "test-host"})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(h.hosts(), 0700); err != nil {
				t.Fatal(err)
			}
			contact := make(chan string, 2)
			action := make(chan string, 2)
			release := make(chan struct{})
			defer close(release)
			var accepted atomic.Int32
			for _, id := range []string{"a-host", "b-host"} {
				ln, host := listenForHostTest(t)
				host.CommandID, host.Version = id, 3
				data, _ := json.Marshal(host)
				if err := os.WriteFile(h.hostFile(id), data, 0600); err != nil {
					t.Fatal(err)
				}
				go func() {
					conn, err := ln.Accept()
					if err != nil {
						return
					}
					defer conn.Close()
					dec, enc := json.NewDecoder(conn), json.NewEncoder(conn)
					var client string
					if dec.Decode(&client) != nil {
						return
					}
					contact <- id
					if accepted.Add(1) == 1 {
						<-release // stall discovery before it can authenticate the first host
					}
					server := strings.Repeat("1", 64)
					_ = enc.Encode(hostChallenge{Nonce: server, Proof: host.proof("host", client, server, agentIdentity{}, false)})
					var req hostRequest
					if dec.Decode(&req) == nil && req.Stop != (agentIdentity{}) {
						action <- id
						_ = enc.Encode(hostReply{OK: true, Proof: host.proof("reply", client, server, req.Stop, true)})
					}
				}()
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			deadline := time.Now().Add(5 * time.Second)
			if reason == "expire" {
				deadline = time.Now().Add(400 * time.Millisecond)
			}
			done := make(chan remote.Result, 1)
			args, _ := json.Marshal(CloseArgs{SessionID: "fixture", PID: 42, PIDBirth: time.Now()})
			go func() {
				done <- e.runners.executeOperator(ctx, &runner{account: accA, slug: "lumen"}, remote.Command{ID: "close-fixture", Kind: "close", Args: args}, deadline)
			}()
			select {
			case <-contact:
			case <-time.After(3 * time.Second):
				t.Fatal("never contacted first host")
			}
			if reason == "cancel" {
				cancel()
			}
			select {
			case id := <-action:
				t.Fatalf("sent stop to %s", id)
			case id := <-contact:
				t.Fatalf("contacted later host %s", id)
			case res := <-done:
				if res.OK {
					t.Fatal("canceled/expired close succeeded")
				}
				select {
				case id := <-contact:
					t.Fatalf("contacted later host %s", id)
				default:
				}
			case <-time.After(750 * time.Millisecond):
				t.Fatal("scan did not stop promptly")
			}
		})
	}
}
