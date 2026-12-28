package engine

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"
)

const (
	hostProtocolVersion = 3 // Do not reuse hosts that can signal an unpinned PGID.
	hostControlTimeout  = time.Second
	// A cold Windows taskkill can take more than three seconds under load.
	// Only an authenticated stop gets this budget, on both sides of the wire.
	hostStopTimeout = 10 * time.Second
)

// Each connection has a fresh nonce from both ends. The host proves its
// identity first; the client then proves it is allowed to issue the command.
// Role labels keep the proofs from being reflected into a different phase.
type hostChallenge struct {
	Nonce string
	Proof []byte
}
type hostRequest struct {
	// A zero identity is a liveness probe. Every stop must supply a match.
	Stop  agentIdentity
	Proof []byte
}
type hostReply struct {
	OK    bool
	Proof []byte
}

func (h hostRecord) proof(phase, client, server string, stop agentIdentity, ok bool) []byte {
	transcript, _ := json.Marshal(struct {
		Version                                    int
		Phase, CommandID, ClientNonce, ServerNonce string
		Agent, Stop                                agentIdentity
		OK                                         bool
	}{hostProtocolVersion, phase, h.CommandID, client, server, h.Agent, stop, ok})
	mac := hmac.New(sha256.New, []byte(h.Token))
	_, _ = mac.Write(transcript)
	return mac.Sum(nil)
}

// A deadline travels inside the authenticated client nonce. Legacy v3 hosts
// accept any 64-byte nonce and ignore the encoding. Both proofs bind the
// entire nonce, so a peer cannot strip or extend the deadline on a new host.
func stopNonce(deadline time.Time) string {
	return fmt.Sprintf("!%016x%s", deadline.UnixNano(), randomHex(24)[:47])
}

func (h hostRecord) call(ctx context.Context, stop agentIdentity) (bool, error) {
	now := time.Now()
	probe := stop == (agentIdentity{})
	limit := now.Add(hostControlTimeout)
	if !probe {
		limit = limit.Add(hostStopTimeout)
	}
	ctx, cancel := context.WithDeadline(ctx, limit)
	defer cancel()
	deadline, _ := ctx.Deadline()
	handshake := minTime(deadline, now.Add(hostControlTimeout))
	dialer := net.Dialer{Deadline: handshake}
	conn, err := dialer.DialContext(ctx, "tcp4", "127.0.0.1:"+strconv.Itoa(h.Port))
	if err != nil {
		return false, err
	}
	defer conn.Close()
	stopOnCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopOnCancel()
	_ = conn.SetDeadline(handshake)
	enc, dec := json.NewEncoder(conn), json.NewDecoder(io.LimitReader(conn, 2048))
	var client string
	if probe {
		client = randomHex(32)
	} else {
		client = stopNonce(deadline)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := enc.Encode(client); err != nil {
		return false, err
	}
	var challenge hostChallenge
	if err := dec.Decode(&challenge); err != nil {
		return false, err
	}
	if len(challenge.Nonce) != 64 || !hmac.Equal(challenge.Proof, h.proof("host", client, challenge.Nonce, agentIdentity{}, false)) {
		return false, errors.New("invalid Agent host proof")
	}
	req := hostRequest{Stop: stop, Proof: h.proof("request", client, challenge.Nonce, stop, false)}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := enc.Encode(req); err != nil {
		return false, err
	}
	_ = conn.SetDeadline(deadline)
	var reply hostReply
	if err := dec.Decode(&reply); err != nil {
		return false, err
	}
	if !hmac.Equal(reply.Proof, h.proof("reply", client, challenge.Nonce, stop, reply.OK)) {
		return false, errors.New("invalid Agent host result proof")
	}
	return reply.OK, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (h hostRecord) serve(ln net.Listener, stop func(context.Context, agentIdentity) bool) {
	var active sync.WaitGroup
	defer active.Wait()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		active.Go(func() {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(hostControlTimeout))
			enc, dec := json.NewEncoder(conn), json.NewDecoder(io.LimitReader(conn, 2048))
			var client string
			if dec.Decode(&client) != nil || len(client) != 64 {
				return
			}
			server := randomHex(32)
			if enc.Encode(hostChallenge{Nonce: server, Proof: h.proof("host", client, server, agentIdentity{}, false)}) != nil {
				return
			}
			var req hostRequest
			if dec.Decode(&req) != nil || !hmac.Equal(req.Proof, h.proof("request", client, server, req.Stop, false)) {
				return
			}
			ok := req.Stop == (agentIdentity{})
			if !ok && stop != nil {
				now := time.Now()
				deadline := now.Add(hostStopTimeout)
				replyDeadline := deadline.Add(hostControlTimeout)
				if client[0] == '!' {
					nanos, err := strconv.ParseInt(client[1:17], 16, 64)
					if err != nil {
						return
					}
					limit := time.Unix(0, nanos)
					deadline = minTime(deadline, limit)
					replyDeadline = minTime(replyDeadline, limit)
				}
				_ = conn.SetDeadline(replyDeadline)
				ctx, cancel := context.WithDeadline(context.Background(), deadline)
				// No more client messages are valid after authorization. EOF
				// abandons the stop, including while it waits for the stop lock.
				go func() {
					var extra [1]byte
					_, _ = conn.Read(extra[:])
					cancel()
				}()
				if ctx.Err() == nil {
					ok = stop(ctx, req.Stop)
				}
				cancel()
			}
			_ = enc.Encode(hostReply{OK: ok, Proof: h.proof("reply", client, server, req.Stop, ok)})
		})
	}
}
