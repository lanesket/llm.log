package proxy

import (
	"net/http"
	"strings"
)

// redactedHeaders carry credentials; their values are never stored.
var redactedHeaders = map[string]bool{
	"authorization":       true,
	"proxy-authorization": true,
	"cookie":              true,
	"set-cookie":          true,
	"x-api-key":           true,
	"api-key":             true,
}

const redactedValue = "[redacted]"

// sanitizeHeaders copies headers for storage, replacing credential values with a placeholder.
func sanitizeHeaders(h http.Header) map[string][]string {
	if len(h) == 0 {
		return nil
	}
	out := make(map[string][]string, len(h))
	for name, values := range h {
		if redactedHeaders[strings.ToLower(name)] {
			out[name] = []string{redactedValue}
			continue
		}
		out[name] = append([]string(nil), values...)
	}
	return out
}
