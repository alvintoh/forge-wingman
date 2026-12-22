package main

import (
	"net/http"
	"strings"

	"github.com/alvintoh/forge-wingman/internal/providers"
)

// withRates keeps the model rate catalogue current before an API request is
// served: the loader reads the collection at most once a minute and otherwise
// answers from its snapshot, so a handler reads rates from the package
// functions as it always did. A nil loader leaves the embedded file's rates.
func withRates(l *providers.Loader, next http.Handler) http.Handler {
	if l == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			l.Load(r.Context())
		}
		next.ServeHTTP(w, r)
	})
}
