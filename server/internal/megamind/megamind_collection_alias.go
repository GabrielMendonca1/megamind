package megamind

import (
	"net/http"
	"strings"
)

func megamindCollectionAlias(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, prefix := range []string{"/api/collections/arca_", "/api/collections/omni_"} {
			if strings.HasPrefix(r.URL.Path, prefix) {
				r = r.Clone(r.Context())
				r.URL.Path = "/api/collections/mm_" + strings.TrimPrefix(r.URL.Path, prefix)
				if r.URL.RawPath != "" {
					r.URL.RawPath = strings.Replace(r.URL.RawPath, prefix, "/api/collections/mm_", 1)
				}
				break
			}
		}
		next.ServeHTTP(w, r)
	})
}
