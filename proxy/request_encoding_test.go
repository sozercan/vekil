package proxy

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReadBodyAcceptsGzipHeaderVariants(t *testing.T) {
	for _, encoding := range []string{"gzip", "GZIP", " gzip ", "x-gzip"} {
		var compressed bytes.Buffer
		writer := gzip.NewWriter(&compressed)
		_, _ = writer.Write([]byte(`{"model":"test"}`))
		_ = writer.Close()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", &compressed)
		req.Header["Content-Encoding"] = []string{encoding}
		body, err := readBody(req)
		if err != nil || string(body) != `{"model":"test"}` {
			t.Errorf("Content-Encoding %q: body = %q, error = %v", encoding, body, err)
		}
	}
}
