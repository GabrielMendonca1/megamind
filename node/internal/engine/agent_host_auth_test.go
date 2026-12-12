package engine

import (
	"bufio"
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func listenForHostTest(t *testing.T) (net.Listener, hostRecord) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln, hostRecord{Token: strings.Repeat("1", 64), Port: ln.Addr().(*net.TCPAddr).Port, Agent: agentIdentity{PID: 42, Birth: time.Now()}}
}

func TestHostCallRejectsImpostor(t *testing.T) {
	ln, host := listenForHostTest(t)
	received := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			received <- ""
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		data, _ := bufio.NewReaderSize(conn, 1024).ReadSlice('\n')
		received <- string(data)
		_, _ = fmt.Fprintln(conn, "true")
	}()
	if ok, _ := host.call(context.Background(), host.Agent); ok {
		t.Error("accepted unauthenticated stop result")
	}
	if wire := <-received; wire == "" || strings.Contains(wire, host.Token) {
		t.Error("daemon failed to challenge the peer without disclosing the key")
	}
}

type acceptNotification struct {
	net.Listener
	accepted chan struct{}
}

func (l *acceptNotification) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if c != nil {
		select {
		case l.accepted <- struct{}{}:
		default:
		}
	}
	return c, err
}

func TestSlowUnauthenticatedClientDoesNotBlockHost(t *testing.T) {
	ln, host := listenForHostTest(t)
	observed := &acceptNotification{Listener: ln, accepted: make(chan struct{}, 1)}
	done := make(chan struct{})
	go func() { defer close(done); host.serve(observed, nil) }()
	defer func() { _ = ln.Close(); <-done }()
	slow, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Close()
	<-observed.accepted
	probed := make(chan bool, 1)
	go func() { ok, _ := host.call(context.Background(), agentIdentity{}); probed <- ok }()
	select {
	case ok := <-probed:
		if !ok {
			t.Error("authenticated probe failed")
		}
	case <-time.After(500 * time.Millisecond):
		t.Error("silent client delayed authenticated probe")
	}
}

func TestHostAllowsSlowAuthenticatedTreeStop(t *testing.T) {
	ln, host := listenForHostTest(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		host.serve(ln, func(ctx context.Context, want agentIdentity) bool {
			// Model one tree termination command taking longer than the old
			// three-second budget, without depending on Windows runner load.
			timer := time.NewTimer(3500 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return false
			case <-timer.C:
				return ctx.Err() == nil && host.Agent.matches(want)
			}
		})
	}()
	defer func() { _ = ln.Close(); <-done }()
	if ok, err := host.call(context.Background(), host.Agent); err != nil || !ok {
		t.Fatalf("slow authenticated stop: ok=%t, err=%v", ok, err)
	}
}

func TestHostRejectsReplayedRequest(t *testing.T) {
	ln, host := listenForHostTest(t)
	done := make(chan struct{})
	go func() { defer close(done); host.serve(ln, nil) }()
	defer func() { _ = ln.Close(); <-done }()
	client := randomHex(32)
	exchange := func(makeRequest func(string) hostRequest) (hostReply, error) {
		conn, err := net.Dial("tcp4", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		enc, dec := json.NewEncoder(conn), json.NewDecoder(conn)
		if err := enc.Encode(client); err != nil {
			t.Fatal(err)
		}
		var challenge hostChallenge
		if err := dec.Decode(&challenge); err != nil {
			t.Fatal(err)
		}
		if err := enc.Encode(makeRequest(challenge.Nonce)); err != nil {
			t.Fatal(err)
		}
		var reply hostReply
		err = dec.Decode(&reply)
		return reply, err
	}
	var captured hostRequest
	reply, err := exchange(func(nonce string) hostRequest {
		captured = hostRequest{Proof: host.proof("request", client, nonce, agentIdentity{}, false)}
		return captured
	})
	if err != nil || !reply.OK {
		t.Fatalf("original request failed: %v", err)
	}
	if _, err := exchange(func(string) hostRequest { return captured }); err == nil {
		t.Fatal("host responded to a replayed request on a new connection")
	}
}

func TestNewClientAuthenticatesWithLegacyV3Host(t *testing.T) {
	for _, slow := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "legacy_timeout"}[slow], func(t *testing.T) {
			verifyLegacyV3Stop(t, slow)
		})
	}
}

func verifyLegacyV3Stop(t *testing.T, slow bool) {
	t.Helper()
	if hostProtocolVersion != 3 {
		t.Fatal("client no longer speaks protocol v3")
	}
	ln, host := listenForHostTest(t)
	legacy := make(chan error, 1)
	go func() {
		legacy <- func() error {
			conn, err := ln.Accept()
			if err != nil {
				return err
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			enc, dec := json.NewEncoder(conn), json.NewDecoder(conn)
			var client string
			// 0.2.0 only checks length. It neither parses the nonce nor
			// reads the connection for cancellation after the request.
			if err := dec.Decode(&client); err != nil || len(client) != 64 {
				return fmt.Errorf("legacy nonce: %v (length %d)", err, len(client))
			}
			server := strings.Repeat("2", 64)
			if err := enc.Encode(hostChallenge{Nonce: server, Proof: host.proof("host", client, server, agentIdentity{}, false)}); err != nil {
				return err
			}
			var req hostRequest
			if err := dec.Decode(&req); err != nil {
				return err
			}
			if !hmac.Equal(req.Proof, host.proof("request", client, server, req.Stop, false)) || !host.Agent.matches(req.Stop) {
				return errors.New("legacy host rejected authenticated stop")
			}
			_ = conn.SetDeadline(time.Now().Add(4 * time.Second)) // legacy stop plus reply margin
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if slow {
				<-ctx.Done() // model a termination taking longer than the compiled-in legacy limit
			}
			return enc.Encode(hostReply{OK: !slow, Proof: host.proof("reply", client, server, req.Stop, !slow)})
		}()
	}()
	if ok, err := host.call(context.Background(), host.Agent); ok != !slow || err != nil {
		t.Errorf("legacy host: got (%t, %v), want (%t, nil)", ok, err, !slow)
	}
	if err := <-legacy; err != nil {
		t.Fatal(err)
	}
}

func TestHostCancelsAuthenticatedStopOnDisconnect(t *testing.T) {
	ln, host := listenForHostTest(t)
	started, canceled, served := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(served)
		host.serve(ln, func(ctx context.Context, _ agentIdentity) bool {
			close(started)
			<-ctx.Done()
			close(canceled)
			return false
		})
	}()
	defer func() { _ = ln.Close(); <-served }()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := make(chan struct{})
	go func() { defer close(done); _, _ = host.call(ctx, host.Agent) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("host did not authenticate stop")
	}
	stop()
	for _, ch := range []chan struct{}{done, canceled} {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatal("disconnect did not promptly cancel authenticated stop")
		}
	}
}

func TestHostDoesNotStartExpiredAuthenticatedStop(t *testing.T) {
	ln, host := listenForHostTest(t)
	action := make(chan struct{}, 1)
	served := make(chan struct{})
	go func() {
		defer close(served)
		host.serve(ln, func(context.Context, agentIdentity) bool { action <- struct{}{}; return true })
	}()
	defer func() { _ = ln.Close(); <-served }()
	conn, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	enc, dec := json.NewEncoder(conn), json.NewDecoder(conn)
	client := stopNonce(time.Now().Add(-time.Second))
	if err := enc.Encode(client); err != nil {
		t.Fatal(err)
	}
	var challenge hostChallenge
	if err := dec.Decode(&challenge); err != nil {
		t.Fatal(err)
	}
	if err := enc.Encode(hostRequest{Stop: host.Agent, Proof: host.proof("request", client, challenge.Nonce, host.Agent, false)}); err != nil {
		t.Fatal(err)
	}
	var reply hostReply
	if err := dec.Decode(&reply); !errors.Is(err, io.EOF) {
		t.Fatalf("expected host to close expired connection, reply=%+v error=%v", reply, err)
	}
	select {
	case <-action:
		t.Fatal("host started a stop after the authenticated deadline")
	default:
	}
}
