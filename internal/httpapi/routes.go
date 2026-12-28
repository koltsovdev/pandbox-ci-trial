package httpapi

import "net/http"

// routes is the surface every API registers its handlers on. *http.ServeMux
// satisfies it.
type routes interface {
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
	Handle(pattern string, handler http.Handler)
}

// routeRegistry registers on a ServeMux and remembers every pattern.
type routeRegistry struct {
	mux      *http.ServeMux
	patterns []string
}

func (r *routeRegistry) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	r.patterns = append(r.patterns, pattern)
	r.mux.HandleFunc(pattern, handler)
}

func (r *routeRegistry) Handle(pattern string, handler http.Handler) {
	r.patterns = append(r.patterns, pattern)
	r.mux.Handle(pattern, handler)
}
