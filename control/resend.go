package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const resendAPIURL = "https://api.resend.com/emails"

// resendMailer sends through Resend's HTTPS API. Outbound SMTP is blocked on
// the cloud VM, so production uses this transport (MAIL_TRANSPORT=resend_api).
// Errors and logs never contain the API key, the recipient or the message body.
type resendMailer struct {
	endpoint, from, key string
	client              *http.Client
	attempts            int
	attemptTimeout      time.Duration
	backoff             time.Duration
	deadline            time.Duration
}

func newResendMailer(endpoint, from, key string) resendMailer {
	return resendMailer{
		endpoint: endpoint, from: from, key: key,
		client: &http.Client{
			// Refuse redirects: the key must only go to the configured endpoint.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		attempts:       3,
		attemptTimeout: 6 * time.Second,
		backoff:        500 * time.Millisecond,
		// Login sends run inside the request; stay well under the server's 30s write timeout.
		deadline: 18 * time.Second,
	}
}

type resendError struct {
	status    int
	retryable bool
}

func (e resendError) Error() string {
	if e.status == 0 {
		return "resend api: request failed"
	}
	return fmt.Sprintf("resend api: status %d", e.status)
}

func (m resendMailer) Send(to, subject, body string) error {
	_, err := m.sendWithID(to, subject, body, "")
	return err
}

func (m resendMailer) sendWithID(to, subject, body, key string) (string, error) {
	payload, err := json.Marshal(map[string]any{"from": m.from, "to": []string{to}, "subject": subject, "text": body})
	if err != nil {
		return "", errors.New("resend api: cannot encode message")
	}
	if key == "" {
		var idem [16]byte
		if _, err = rand.Read(idem[:]); err != nil {
			return "", errors.New("resend api: cannot create idempotency key")
		}
		key = hex.EncodeToString(idem[:])
	}
	ctx, cancel := context.WithTimeout(context.Background(), m.deadline)
	defer cancel()

	var last error
	for attempt := 1; attempt <= m.attempts; attempt++ {
		if attempt > 1 {
			wait := m.backoff << (attempt - 2)
			select {
			case <-ctx.Done():
				log.Printf("resend api: gave up after %d attempt(s): deadline", attempt-1)
				return "", last
			case <-time.After(wait):
			}
		}
		id, err := m.post(ctx, payload, key)
		if err == nil {
			log.Printf("resend api: accepted id=%s attempt=%d", id, attempt)
			return id, nil
		}
		last = err
		var re resendError
		if !errors.As(err, &re) || !re.retryable {
			break
		}
	}
	log.Printf("resend api: delivery failed: %v", last)
	return "", last
}

func (m resendMailer) post(parent context.Context, payload []byte, idempotencyKey string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, m.attemptTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", resendError{}
	}
	req.Header.Set("Authorization", "Bearer "+m.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", idempotencyKey)
	req.Header.Set("User-Agent", "megamind-control")
	resp, err := m.client.Do(req)
	if err != nil {
		// Transport errors carry only the URL, never headers; still, keep them out.
		return "", resendError{retryable: true}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var out struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(data, &out)
		return safeID(out.ID), nil
	}
	retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
	return "", resendError{status: resp.StatusCode, retryable: retryable}
}

func safeID(id string) string {
	if id == "" || len(id) > 64 || strings.Trim(id, "0123456789abcdefABCDEF-") != "" {
		return "unknown"
	}
	return id
}

// readSecretFile reads a small restricted (0600) secret file.
func readSecretFile(name, path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 4096 {
		return "", fmt.Errorf("%s must be a restricted (0600) regular file", name)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("cannot read %s", name)
	}
	return strings.TrimSpace(string(data)), nil
}

func loadResend() (resendMailer, error) {
	endpoint := env("RESEND_API_URL", resendAPIURL)
	from := normalize(os.Getenv("SMTP_FROM"))
	path := os.Getenv("RESEND_API_KEY_FILE")
	if path == "" {
		return resendMailer{}, errors.New("MAIL_TRANSPORT=resend_api requires RESEND_API_KEY_FILE")
	}
	key, err := readSecretFile("RESEND_API_KEY_FILE", path)
	if err != nil {
		return resendMailer{}, err
	}
	if key == "" || strings.ContainsAny(key, " \t\r\n") {
		return resendMailer{}, errors.New("RESEND_API_KEY_FILE holds an invalid key")
	}
	if from == "" {
		return resendMailer{}, errors.New("MAIL_TRANSPORT=resend_api requires SMTP_FROM")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return resendMailer{}, errors.New("invalid RESEND_API_URL")
	}
	if os.Getenv("CONTROL_REQUIRE_PRODUCTION_SMTP") == "1" && endpoint != resendAPIURL {
		return resendMailer{}, errors.New("production requires RESEND_API_URL=" + resendAPIURL)
	}
	return newResendMailer(endpoint, from, key), nil
}

// loadMailer picks the transport: MAIL_TRANSPORT=smtp (default) or resend_api.
func loadMailer() (mailer, error) {
	switch t := env("MAIL_TRANSPORT", "smtp"); t {
	case "smtp":
		m, err := loadSMTP()
		if err != nil {
			return nil, err
		}
		return m, nil
	case "resend_api":
		return loadResend()
	default:
		return nil, errors.New("MAIL_TRANSPORT must be smtp or resend_api")
	}
}
