// Package ui holds the look shared by the device dashboard (internal/web)
// and the orchestrator UI, so the two match.
//
// Serve Static at /ui-static/ and link /ui-static/roomnode.css first. App-
// specific rules go in each app's own stylesheet, loaded after it; change
// this file only for things both UIs use.
//
// Page shell (see roomnode.css for the full component list):
//
//	<body class="rn">
//	  <aside class="rn-side"> brand, .rn-nav groups </aside>
//	  <main class="rn-main"> .rn-head, then .rn-card / .rn-grid </main>
package ui

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed static
var static embed.FS

// Static is the shared assets (roomnode.css).
var Static, _ = fs.Sub(static, "static")

// Handler serves Static; mount it with http.StripPrefix("/ui-static/", ...).
func Handler() http.Handler {
	return http.FileServerFS(Static)
}
