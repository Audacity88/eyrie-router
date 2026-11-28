//go:build !eyrie_nostatic

package server

import "embed"

// The dashboard build (make embed) copies web/dist into static/. Build with
// -tags eyrie_nostatic to compile without it, for example in tests or on a
// checkout where the frontend has not been built.
//
//go:embed all:static
var staticFS embed.FS

const staticRoot = "static"
