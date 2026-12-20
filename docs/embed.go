// Package docs embeds the canonical OpenAPI 3.0.3 specification so the HTTP server
// serves the exact same specification file maintained in docs/openapi.yaml with zero duplication.
package docs

import _ "embed"

// OpenAPIYAML holds the raw UTF-8 YAML bytes of docs/openapi.yaml.
//
//go:embed openapi.yaml
var OpenAPIYAML []byte
