// Package defaults contains the catalogs available in a standalone Eyrie binary.
package defaults

import _ "embed"

// RegistryJSON is the framework catalog shipped with Eyrie.
//
//go:embed registry.json
var RegistryJSON string

// PersonasJSON is the persona catalog shipped with Eyrie.
//
//go:embed personas.json
var PersonasJSON string
