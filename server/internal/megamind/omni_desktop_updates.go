package megamind

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
)

const omniDesktopUploadLimit int64 = 600 << 20

var omniDesktopChannel = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
var omniDesktopFilename = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$`)

func omniDesktopValidPath(channel, file string) bool {
	if !omniDesktopChannel.MatchString(channel) || !omniDesktopFilename.MatchString(file) || strings.Contains(file, "..") {
		return false
	}
	switch filepath.Ext(file) {
	case ".exe", ".zip", ".dmg", ".blockmap":
		return true
	case ".yml":
		return file == "latest.yml" || file == "latest-mac.yml"
	}
	return false
}

func registerOmniDesktopRoutes(se *core.ServeEvent) {
	// Separate from the JSON group: streaming uploads have their own body limit.
	g := se.Router.Group(companyAPIPrefix() + "/desktop/updates")
	bindOmniHTTPErrorEnvelope(g)
	g.BindFunc(func(e *core.RequestEvent) error {
		e.Response.Header().Set("Cache-Control", "no-store")
		if !omniSecure(e) {
			return omniError(e, "forbidden")
		}
		return e.Next()
	})
	g.GET("/{channel}/{file}", omniDesktopDownload)
	g.PUT("/{channel}/{file}", omniDesktopUpload).Unbind(apis.DefaultBodyLimitMiddlewareId)
}

func omniDesktopRoot() (*os.Root, error) {
	dir := env("DESKTOP_UPDATES_DIR")
	if dir == "" {
		dir = "/var/lib/omni/desktop-updates"
	}
	// Provisioned by the operator, not created by unauthenticated traffic.
	return os.OpenRoot(dir)
}

func omniDesktopDownload(e *core.RequestEvent) error {
	if _, _, f := omniDeviceUser(e); f != nil {
		return omniWriteError(e, f)
	}
	channel, file := e.Request.PathValue("channel"), e.Request.PathValue("file")
	if !omniDesktopValidPath(channel, file) {
		return omniError(e, "invalid_request")
	}
	root, err := omniDesktopRoot()
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	defer root.Close()
	f, err := root.Open(channel + "/" + file)
	if err != nil {
		return omniError(e, "not_found")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return omniError(e, "not_found")
	}
	e.Response.Header().Set("X-Content-Type-Options", "nosniff")
	e.Response.Header().Set("Cache-Control", "private, max-age=3600, must-revalidate")
	if strings.HasSuffix(file, ".yml") {
		e.Response.Header().Set("Cache-Control", "private, no-cache")
		e.Response.Header().Set("Content-Type", "application/yaml")
	}
	e.Response.Header().Add("Vary", "Authorization")
	if err := http.NewResponseController(e.Response).SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return omniDesktopTransferError(e, "write_deadline", err)
	}
	http.ServeContent(e.Response, e.Request, file, info.ModTime(), f)
	return nil
}

func omniDesktopUpload(e *core.RequestEvent) error {
	secret := env("DESKTOP_PUBLISH_TOKEN")
	// Hash both sides so the constant-time comparison always has equal lengths.
	expected := sha256.Sum256([]byte(secret))
	supplied := sha256.Sum256([]byte(strings.TrimPrefix(e.Request.Header.Get("Authorization"), "Bearer ")))
	if secret == "" || !strings.HasPrefix(e.Request.Header.Get("Authorization"), "Bearer ") || subtle.ConstantTimeCompare(expected[:], supplied[:]) != 1 {
		return omniError(e, "unauthenticated")
	}
	channel, file := e.Request.PathValue("channel"), e.Request.PathValue("file")
	if !omniDesktopValidPath(channel, file) {
		return omniError(e, "invalid_request")
	}
	if e.Request.ContentLength > omniDesktopUploadLimit {
		return e.JSON(http.StatusRequestEntityTooLarge, map[string]any{"error": map[string]string{"code": "payload_too_large", "message": "Upload exceeds 600 MiB."}})
	}
	// These authenticated transfers can outlive PocketBase's five-minute
	// deadlines. Clear the response deadline too: PUT responds after reading.
	controller := http.NewResponseController(e.Response)
	if err := controller.SetReadDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return omniDesktopTransferError(e, "read_deadline", err)
	}
	if err := controller.SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return omniDesktopTransferError(e, "write_deadline", err)
	}
	// The real router wraps every body in a replay cache which spills to
	// os.TempDir after 16 MiB. Artifacts are read once; stream the underlying
	// body instead. The router still owns/cleans up its wrapper.
	if replay, ok := e.Request.Body.(*router.RereadableReadCloser); ok {
		e.Request.Body = replay.ReadCloser
	}
	root, err := omniDesktopRoot()
	if err != nil {
		return omniDesktopTransferError(e, "open_root", err)
	}
	defer root.Close()
	if err := root.MkdirAll(channel, 0750); err != nil {
		return omniDesktopTransferError(e, "mkdir_channel", err)
	}
	dir, err := root.OpenRoot(channel)
	if err != nil {
		return omniDesktopTransferError(e, "open_channel", err)
	}
	defer dir.Close()
	tmp := ".upload-" + rand.Text()
	f, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0640)
	if err != nil {
		return omniDesktopTransferError(e, "create_temp", err)
	}
	defer dir.Remove(tmp)
	defer f.Close()
	body := http.MaxBytesReader(e.Response, e.Request.Body, omniDesktopUploadLimit)
	if _, err = io.Copy(f, body); err != nil {
		return omniDesktopTransferError(e, "copy", err)
	}
	if err := f.Sync(); err != nil {
		return omniDesktopTransferError(e, "sync", err)
	}
	if err := f.Close(); err != nil {
		return omniDesktopTransferError(e, "close", err)
	}
	if err := dir.Rename(tmp, file); err != nil {
		return omniDesktopTransferError(e, "rename", err)
	}
	return e.NoContent(http.StatusNoContent)
}

// Keep filesystem paths and transport errors in internal logs, not responses.
func omniDesktopTransferError(e *core.RequestEvent, operation string, err error) error {
	status, code, message := http.StatusServiceUnavailable, "upstream_unavailable", "Upstream unavailable."
	var tooLarge *http.MaxBytesError
	var transport net.Error
	switch {
	case errors.As(err, &tooLarge):
		status, code, message = http.StatusRequestEntityTooLarge, "payload_too_large", "Upload exceeds 600 MiB."
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &transport) && transport.Timeout():
		status, code, message = http.StatusRequestTimeout, "request_timeout", "Transfer timed out."
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, context.Canceled):
		status, code, message = http.StatusBadRequest, "invalid_request", "Incomplete transfer."
	}
	e.App.Logger().Error("omni desktop transfer failed", "operation", operation, "error", err, "status", status)
	return e.JSON(status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}
