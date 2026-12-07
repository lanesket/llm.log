package proxy

import (
	"net/http"
	"testing"
)

func TestSanitizeHeadersRedactsCredentials(t *testing.T) {
	h := http.Header{}
	h.Set("Authorization", "Bearer sk-secret")
	h.Set("X-Api-Key", "sk-other")
	h.Set("Content-Type", "application/json")
	h.Add("Set-Cookie", "session=abc")

	got := sanitizeHeaders(h)
	if v := got["Authorization"]; len(v) != 1 || v[0] != redactedValue {
		t.Errorf("Authorization = %v, want redacted", v)
	}
	if v := got["X-Api-Key"]; len(v) != 1 || v[0] != redactedValue {
		t.Errorf("X-Api-Key = %v, want redacted", v)
	}
	if v := got["Set-Cookie"]; len(v) != 1 || v[0] != redactedValue {
		t.Errorf("Set-Cookie = %v, want redacted", v)
	}
	if v := got["Content-Type"]; len(v) != 1 || v[0] != "application/json" {
		t.Errorf("Content-Type = %v, want application/json", v)
	}
}

func TestSanitizeHeadersEmpty(t *testing.T) {
	if got := sanitizeHeaders(nil); got != nil {
		t.Errorf("sanitizeHeaders(nil) = %v, want nil", got)
	}
}
