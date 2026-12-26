package remote

import (
	"context"
	"net/http"
)

// TeamAct claims an approval or reports how its command ended.
func (h *Hub) TeamAct(ctx context.Context, c Company, bearer, id string, body any) error {
	// A redirect to a login page is not permission to run a command.
	client := *h.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return do(ctx, &client, request{method: http.MethodPost, url: c.API() + "/teams/acts/" + id, bearer: bearer, json: body})
}
