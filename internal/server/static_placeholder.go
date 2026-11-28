//go:build eyrie_nostatic

package server

import "embed"

// A tracked placeholder page, so the server compiles without the generated
// frontend in static/ (which is ignored by git).
//
//go:embed nostatic
var staticFS embed.FS

const staticRoot = "nostatic"
