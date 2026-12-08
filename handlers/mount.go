package handlers

import "net/http"

func Mount(mux *http.ServeMux, prefix string, handle http.Handler) {
	handle = http.StripPrefix(prefix, handle)
	mux.Handle(prefix+"/", handle)
	mux.HandleFunc(prefix, func(write http.ResponseWriter, run *http.Request) {
		run.URL.Path = prefix + "/"
		run.URL.RawPath = ""
		handle.ServeHTTP(write, run)
	})
}
