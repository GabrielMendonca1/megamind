package bodylimit

import (
	"encoding/json"
	"io"
	"net/http"
)

func read(resp *http.Response, w http.ResponseWriter, r *http.Request) {
	_, _ = io.ReadAll(resp.Body)                // want `this answer is read without a limit`
	_ = json.NewDecoder(resp.Body).Decode(nil) // want `this answer is read without a limit`

	_, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = json.NewDecoder(http.MaxBytesReader(w, resp.Body, 1<<20)).Decode(nil)
	_, _ = io.ReadAll(r.Body) // limited for every route
}
