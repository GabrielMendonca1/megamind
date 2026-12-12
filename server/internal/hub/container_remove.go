package hub

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

var dockerSocketPath = "/var/run/docker.sock"

func dockerSocketAvailable() bool {
	_, err := os.Stat(dockerSocketPath)
	return err == nil
}

var dockerSocketClient = &http.Client{
	Timeout: 25 * time.Second,
	Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", dockerSocketPath)
		},
	},
}

var hubContainerIDPattern = regexp.MustCompile(`^[a-fA-F0-9]{12,64}$`)

func (h *Hub) removeContainer(e *core.RequestEvent) error {
	containerID := e.Request.URL.Query().Get("container")
	if !hubContainerIDPattern.MatchString(containerID) {
		return e.BadRequestError("invalid container id", nil)
	}

	endpoint := "http://localhost/containers/" + url.PathEscape(containerID) + "?force=true"
	req, err := http.NewRequestWithContext(e.Request.Context(), http.MethodDelete, endpoint, nil)
	if err != nil {
		return e.InternalServerError("", err)
	}

	resp, err := dockerSocketClient.Do(req)
	if err != nil {
		return e.InternalServerError("docker request failed", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return e.InternalServerError("docker: "+string(body), nil)
	}

	if record, err := e.App.FindRecordById("containers", containerID); err == nil {
		_ = e.App.Delete(record)
	}

	return e.JSON(http.StatusOK, map[string]any{"removed": containerID})
}
