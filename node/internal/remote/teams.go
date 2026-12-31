package remote

import (
	"context"
	"errors"
	"net/http"
)

// TeamAct claims an approval or reports how its command ended. Only the 204 of
// the hub is a yes: a page in front of it can answer 200 too.
func (h *Hub) TeamAct(ctx context.Context, c Company, bearer, id string, body map[string]any) error {
	// A redirect to a login page is not permission to run a command.
	client := *h.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return do(ctx, &client, request{method: http.MethodPost, url: c.API() + "/teams/acts/" + id, bearer: bearer, json: body, requireNoContent: true})
}

// ActOver is the hub's own word that an act is over or gone there. What stands
// in front of the hub answers 409 and 404 too, without its code.
func ActOver(err error) bool {
	s, ok := errors.AsType[*StatusError](err)
	return ok && (s.Status == http.StatusConflict && s.Code == "conflict" || s.Status == http.StatusNotFound && s.Code == "not_found")
}
