// Package api holds the HTTP API's contract. It is written by hand, before the
// code, and the tests hold every response to it.
package api

import _ "embed"

// OpenAPI is openapi.yaml.
//
//go:embed openapi.yaml
var OpenAPI []byte
