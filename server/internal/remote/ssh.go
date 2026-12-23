package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	execTimeout    = 60 * time.Second
	maxExecTimeout = 600 * time.Second
	sshOutputLimit = 64 << 10
	macFileLimit   = 256 << 10
)

type sshResult struct {
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	ExitCode  *int   `json:"exit_code"`
	Bytes     int64  `json:"bytes_saida"`
	Truncated bool   `json:"truncado"`
	TimedOut  bool   `json:"tempo_esgotado,omitempty"`
	Warning   string `json:"aviso,omitempty"`
	Problem   string `json:"erro,omitempty"`
}

type sshCapture struct {
	mu             sync.Mutex
	stdout, stderr bytes.Buffer
	left           int
	total          int64
}

func newSSHCapture(max int) *sshCapture { return &sshCapture{left: max} }

type sshWriter struct {
	capture *sshCapture
	stderr  bool
}

func (c *sshCapture) writer(stderr bool) io.Writer { return sshWriter{c, stderr} }
func (w sshWriter) Write(p []byte) (int, error) {
	c := w.capture
	c.mu.Lock()
	defer c.mu.Unlock()
	c.total += int64(len(p))
	n := min(len(p), c.left)
	if w.stderr {
		c.stderr.Write(p[:n])
	} else {
		c.stdout.Write(p[:n])
	}
	c.left -= n
	return len(p), nil // Drain the channel even after reaching the cap, so SSH can finish.
}
func (c *sshCapture) result() sshResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	result := sshResult{Stdout: c.stdout.String(), Stderr: c.stderr.String(), Bytes: c.total}
	if c.total > int64(c.stdout.Len()+c.stderr.Len()) {
		result.Truncated = true
		result.Warning = "Saída truncada no limite de bytes desta ferramenta."
	}
	return result
}

func runSSH(ctx context.Context, t sshTarget, signer ssh.Signer, command string, limit int) sshResult {
	capture := newSSHCapture(limit)
	exit, err := sshCommand(ctx, t, signer, command, capture)
	result := capture.result()
	result.ExitCode = exit
	var dialErr *sshDialError
	switch {
	case errors.As(err, &dialErr) && !errors.Is(ctx.Err(), context.Canceled):
		result.Problem = "conexão TCP falhou: " + sshSocketDetail(dialErr.err)
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		result.Problem = "Tempo limite da execução SSH excedido. Confirme no destino se o processo encerrou."
	case ctx.Err() != nil:
		result.Problem = "Execução SSH cancelada."
	case err != nil:
		result.Problem = sshFailureProblem(t, err)
	case exit != nil && *exit != 0:
		result.Problem = "O comando retornou um código de saída diferente de zero."
	}
	return result
}

type sshDialError struct{ err error }

func (e *sshDialError) Error() string { return e.err.Error() }
func (e *sshDialError) Unwrap() error { return e.err }

func sshSocketDetail(err error) string {
	var dns *net.DNSError
	var socket net.Error
	var errno syscall.Errno
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &socket) && socket.Timeout():
		return "tempo limite excedido"
	case errors.As(err, &dns):
		return "não foi possível resolver o endereço"
	case errors.As(err, &errno):
		return errno.Error() // local OS error, without endpoint or file paths
	case errors.Is(err, net.ErrClosed):
		return "conexão fechada"
	default:
		return "não foi possível abrir a conexão"
	}
}

func sshFailureProblem(t sshTarget, err error) string {
	var negotiation *ssh.AlgorithmNegotiationError
	var channel *ssh.OpenChannelError
	var missingExit *ssh.ExitMissingError
	var socket net.Error
	const handshake = "ssh: handshake failed: "
	text := err.Error()
	if detail, ok := strings.CutPrefix(text, handshake); ok {
		switch {
		case detail == "ssh: host key mismatch" && t.hostKey != nil:
			return "chave de host não confere com a fixada (esperado " + ssh.FingerprintSHA256(t.hostKey) + ")"
		case strings.HasPrefix(detail, "ssh: unable to authenticate,"):
			return "autenticação recusada para " + t.User
		case errors.As(err, &socket) && socket.Timeout():
			return "conexão TCP falhou: tempo limite durante o handshake SSH"
		}
	}

	// SSH errors can contain peer-supplied text or echo the entire command.
	// Keep only known-safe diagnostics; never return arbitrary remote text.
	var detail string
	switch {
	case errors.As(err, &negotiation):
		detail = "ssh: no common algorithm for " + negotiation.What // local protocol label
	case errors.As(err, &channel):
		detail = fmt.Sprintf("ssh: abertura de sessão recusada (código %d)", channel.Reason)
	case errors.As(err, &missingExit):
		detail = missingExit.Error()
	case errors.Is(err, io.EOF):
		detail = "EOF"
	case errors.Is(err, io.ErrUnexpectedEOF):
		detail = "unexpected EOF"
	case errors.As(err, &socket):
		detail = sshSocketDetail(err)
	case strings.HasPrefix(text, "ssh: command "):
		detail = "ssh: execução do comando recusada"
	case strings.HasPrefix(strings.TrimPrefix(text, handshake), "ssh: disconnect,"):
		detail = "ssh: conexão encerrada pelo servidor"
	default:
		switch strings.TrimPrefix(text, handshake) {
		case "ssh: junk character in version line", "ssh: overflow reading version string", "ssh: signature parse error", "ssh: tipo de chave de host fixada não suportado":
			detail = text
		default:
			detail = "diagnóstico adicional omitido para não expor dados sensíveis"
		}
	}
	if runes := []rune(detail); len(runes) > 300 {
		detail = string(runes[:299]) + "…"
	}
	return "Falha na execução SSH: " + detail
}

func pinnedHostKeyAlgorithms(key ssh.PublicKey) []string {
	if key == nil {
		return nil
	}
	switch kind := key.Type(); kind {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521:
		return []string{kind}
	case ssh.KeyAlgoRSA:
		// SSH negotiates in client order: SHA-1 is used only if it is the
		// sole common RSA algorithm. The same public key is checked for all three.
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	default:
		return nil // never negotiate certificate algorithms for a raw key pin
	}
}

// A VM command holds a stdin lease of this server. EOF or an expired lease
// kills the foreground process group as root, including children of sudo.
// The target also enforces the time limit itself ($2 seconds): TERM to the
// group, KILL 5 s later, and exit 124 with vmTimeoutMarker on stderr, so the
// caller learns for certain that the process ended instead of guessing.
// Programs which detach into another process group are intentionally excluded.
const vmLeaseScript = `
set -m
exec 4>&2 2>/dev/null
flag=$(mktemp) || exit 125
exec 3<&0
bash -lc "$1" </dev/null 3<&- 2>&4 4>&- &
child=$!
(while IFS= read -r -t 5 <&3; do :; done; kill -KILL -- "-$child" 2>/dev/null) &
watch=$!
(sleep "$2"; rm -f "$flag"; kill -TERM -- "-$child" 2>/dev/null; sleep 5; kill -KILL -- "-$child" 2>/dev/null) </dev/null 3<&- &
timer=$!
trap 'kill -- "-$watch" "-$timer" 2>/dev/null; kill -KILL -- "-$child" 2>/dev/null; rm -f "$flag"; true' EXIT
wait "$child"
code=$?
if [ ! -e "$flag" ]; then
  printf '%s\n' "megamind: tempo limite de $2 s; processo encerrado no destino" >&4
  exit 124
fi
exit "$code"
`

// vmTimeoutMarker is how vmLeaseScript reports that it ended the command.
const vmTimeoutMarker = "megamind: tempo limite de "

// vmTimeoutGrace is how long this server waits past the time limit for the
// target to report the kill before it drops the connection (and the lease).
const vmTimeoutGrace = 15 * time.Second

type supervisedSSHKey struct{}

func useSSHLease(ctx context.Context, s *ssh.Session) func() {
	lease, cancel := context.WithCancel(ctx)
	read, write := io.Pipe()
	s.Stdin = read
	go func() {
		defer write.Close()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			if _, err := io.WriteString(write, "\n"); err != nil {
				return
			}
			select {
			case <-lease.Done():
				return
			case <-tick.C:
			}
		}
	}()
	return func() { cancel(); _ = read.Close(); _ = write.Close() }
}

func sshCommand(ctx context.Context, t sshTarget, signer ssh.Signer, command string, c *sshCapture) (*int, error) {
	s, cleanup, err := openSSH(ctx, t, signer)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	s.Stdout, s.Stderr = c.writer(false), c.writer(true)
	if ctx.Value(supervisedSSHKey{}) == true {
		defer useSSHLease(ctx, s)()
	}
	if err = s.Run(command); err != nil {
		var exit *ssh.ExitError
		if errors.As(err, &exit) {
			code := exit.ExitStatus()
			return &code, nil
		}
		return nil, err
	}
	code := 0
	return &code, nil
}

func openSSH(ctx context.Context, t sshTarget, signer ssh.Signer) (*ssh.Session, func(), error) {
	hostKeyAlgorithms := pinnedHostKeyAlgorithms(t.hostKey)
	if len(hostKeyAlgorithms) == 0 {
		return nil, nil, errors.New("ssh: tipo de chave de host fixada não suportado")
	}
	d := net.Dialer{Timeout: 8 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", t.address)
	if err != nil {
		return nil, nil, &sshDialError{err}
	}

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	cleanup := func() { stop(); _ = conn.Close() }
	// Bound the handshake even when the requested command has a long timeout.
	if err = conn.SetDeadline(time.Now().Add(8 * time.Second)); err != nil {
		cleanup()
		return nil, nil, err
	}
	wire, channels, requests, err := ssh.NewClientConn(conn, t.address, &ssh.ClientConfig{
		User:              t.User,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback:   ssh.FixedHostKey(t.hostKey),
		HostKeyAlgorithms: hostKeyAlgorithms,
	})
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	if err = conn.SetDeadline(time.Time{}); err != nil {
		cleanup()
		return nil, nil, err
	}
	client := ssh.NewClient(wire, channels, requests)

	s, err := client.NewSession()
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return s, func() { cleanup(); _ = client.Close() }, nil
}
