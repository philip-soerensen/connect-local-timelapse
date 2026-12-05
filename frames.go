package main

import (
	"errors"
	"net/http"

	"github.com/prusa3d/prusa-connect/sdk/routesapi"
)

// Bounds on the picture a frame may declare: 4096 pixels a side and 4096 by
// 2160 in all (4K). The decoder holds the whole picture, so a small file
// declaring a huge one is refused before it is decoded (reencodeFrame).
const (
	maxFrameSide   = 4096
	maxFramePixels = 4096 * 2160
)

// errTooLarge is the answer to a frame declaring a picture beyond the bounds.
var errTooLarge = errors.New("the camera's picture is larger than 4096 pixels a side or 4096 by 2160 in all")

// checkSize refuses a picture beyond the bounds.
func checkSize(w, h int) error {
	if w <= 0 || h <= 0 || w > maxFrameSide || h > maxFrameSide || w*h > maxFramePixels {
		return errTooLarge
	}
	return nil
}

// callerRequired refuses every request that names no principal, before any
// route sees it, except GET /healthz, which answers "ok" and nothing else.
// The host resolves a principal before it relays a request, so this never
// fires on one that came through it; it keeps a route from ever reading an
// empty subject, which access.check would take for the module itself.
func callerRequired(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if routesapi.PrincipalOf(r) == "" && !(r.Method == http.MethodGet && r.URL.Path == "/healthz") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"the request names no caller"}` + "\n"))
			return
		}
		next.ServeHTTP(w, r)
	})
}
