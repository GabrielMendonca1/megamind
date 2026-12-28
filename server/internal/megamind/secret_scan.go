package megamind

import (
	"bytes"
	"encoding/binary"
	"image/png"
	"io"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/henrygd/beszel/internal/redact"
)

// No matched value is returned or logged. Match common credentials even when
// they were never configured on the hub. Deployment-specific secrets can be
// supplied as newline-separated literals in MEGAMIND_SECRET_VALUES.
var omniCredential = regexp.MustCompile(`(?i)-----BEGIN [A-Z ]*PRIVATE KEY-----|\b(?:gh[pousr]_[A-Za-z0-9_]{30,}|github_pat_[A-Za-z0-9_]{30,}|AKIA[A-Z0-9]{16}|sk-(?:proj-)?[A-Za-z0-9_-]{20,}|xox[baprs]-[A-Za-z0-9-]{12,}|eyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]{12,})\b|\b(?:https?|ssh)://[^/\s]+:[^/\s]+@|[?&](?:access_token|auth|client_secret|credential|key|password|secret|signature|token|x-amz-signature)=[^&#\s]+`)

func omniSecretText(text string) bool {
	// Scan the literal and one URL-decoding, not a recursively decoded payload.
	if omniCredential.MatchString(text) || omniDeploymentSecret(text) {
		return true
	}
	decoded, err := url.PathUnescape(text)
	return err == nil && decoded != text && (omniCredential.MatchString(decoded) || omniDeploymentSecret(decoded))
}

// omniDeploymentSecret: text has a value of MEGAMIND_SECRET_VALUES.
func omniDeploymentSecret(text string) bool {
	for value := range strings.SplitSeq(os.Getenv("MEGAMIND_SECRET_VALUES"), "\n") {
		if value != "" && strings.Contains(text, value) {
			return true
		}
	}
	return false
}

func omniSecretValue(v any) bool {
	switch x := v.(type) {
	case string:
		return omniSecretText(x)
	case map[string]any:
		for k, v := range x {
			if omniSecretText(k) || omniSecretValue(v) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(x, omniSecretValue)
	case []map[string]any:
		for _, v := range x {
			if omniSecretValue(v) {
				return true
			}
		}
	}
	return false
}

// omniSecretScan refuses credentials in arguments and files.
func omniSecretScan(a any, files []*omniChatAttachment) *omniFailure {
	return omniScanPayload(a, files, false)
}

// omniStrictScan also refuses files it cannot inspect (an operator send
// stamped as the owner's own words).
func omniStrictScan(a any, files []*omniChatAttachment) *omniFailure {
	return omniScanPayload(a, files, true)
}

func omniScanPayload(a any, files []*omniChatAttachment, inspectableOnly bool) *omniFailure {
	if omniSecretValue(a) {
		return omniFail("secret_detected")
	}
	for _, f := range files {
		if omniSecretText(f.name) || omniSecretText(f.mime) {
			return omniFail("secret_detected")
		}
		r, err := f.file.Reader.Open()
		if err != nil {
			return omniFail("upstream_unavailable")
		}
		data, err := io.ReadAll(io.LimitReader(r, omniChatAttachmentSize+1))
		_ = r.Close()
		if err != nil {
			return omniFail("upstream_unavailable")
		}
		if len(data) > omniChatAttachmentSize {
			return omniFail("invalid_request")
		}
		if omniSecretText(string(data)) {
			return omniFail("secret_detected")
		}
		if inspectableOnly && !(utf8.Valid(data) && !bytes.ContainsRune(data, 0)) && !omniInspectablePNG(data) {
			return omniFail("invalid_request")
		}
	}
	return nil
}

// Allow bounded PNG images, not arbitrary compressed metadata, private chunks,
// or an opaque payload appended to a valid image. The decoder checks the chunk
// CRCs, structure, and compressed image stream; dimensions bound its allocation.
func omniInspectablePNG(data []byte) bool {
	const signature = "\x89PNG\r\n\x1a\n"
	if !bytes.HasPrefix(data, []byte(signature)) {
		return false
	}
	for chunks := data[len(signature):]; len(chunks) >= 12; {
		n := uint64(binary.BigEndian.Uint32(chunks[:4]))
		if n > uint64(len(chunks)-12) {
			return false
		}
		switch string(chunks[4:8]) {
		case "IHDR", "PLTE", "IDAT", "tRNS", "gAMA", "cHRM", "sRGB", "pHYs", "sBIT", "bKGD":
		case "IEND":
			if n != 0 || len(chunks) != 12 {
				return false
			}
			cfg, err := png.DecodeConfig(bytes.NewReader(data))
			if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 16<<20 {
				return false
			}
			_, err = png.Decode(bytes.NewReader(data))
			return err == nil
		default:
			return false
		}
		chunks = chunks[int(n)+12:]
	}
	return false
}

// Transcript output stays readable, but credentials are removed before any
// command result is persisted, and again before a stored one is returned: an
// older client removes less, and so did an older server.
func omniRedactTranscript(v any) any {
	switch x := v.(type) {
	case string:
		if omniDeploymentSecret(x) {
			return redact.Mark // looked for before anything is cut out of it
		}
		if x = redact.Text(x); omniSecretText(x) {
			return redact.Mark
		}
		return x
	case []any:
		out := make([]any, len(x))
		for i, v := range x {
			out[i] = omniRedactTranscript(v)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for key, v := range x {
			if !omniSecretText(key) {
				out[key] = omniRedactTranscript(v)
			}
		}
		return out
	default:
		return v
	}
}
