package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
	"github.com/sozercan/vekil/auth"
	"github.com/sozercan/vekil/logger"
)

func decodeCompressedRequestForTest(t *testing.T, r *http.Request) []byte {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("read upstream body: %v", err)
	}
	if r.ContentLength != int64(len(raw)) {
		t.Errorf("Content-Length = %d, wire body = %d", r.ContentLength, len(raw))
	}
	var reader io.Reader = bytes.NewReader(raw)
	switch r.Header.Get("Content-Encoding") {
	case "gzip":
		reader, err = gzip.NewReader(reader)
	case "zstd":
		var decoder *zstd.Decoder
		decoder, err = zstd.NewReader(reader)
		if err == nil {
			defer decoder.Close()
		}
		reader = decoder
	}
	if err != nil {
		t.Errorf("open upstream body: %v", err)
		return nil
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		t.Errorf("decode upstream body: %v", err)
	}
	return body
}

func TestProviderRequestCompressionOnTheWire(t *testing.T) {
	const response = `{"id":"c","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
	text := strings.Repeat("compressible source text\n", 2000)
	for _, tc := range []struct {
		name, compression, content, wantEncoding string
	}{
		{"off by default", "", text, ""},
		{"gzip", "gzip", text, "gzip"},
		{"zstd", "zstd", text, "zstd"},
		{"small body", "zstd", "hello", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var encodings []string
			var bodies [][]byte
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				encodings = append(encodings, r.Header.Get("Content-Encoding"))
				bodies = append(bodies, decodeCompressedRequestForTest(t, r))
				w.Header().Set("Content-Type", "application/json")
				if len(bodies) == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				_, _ = io.WriteString(w, response)
			}))
			defer upstream.Close()
			h, err := NewProxyHandler(auth.NewTestAuthenticator("t"), logger.New(logger.LevelError), WithProvidersConfig(ProvidersConfig{
				Providers: []ProviderConfig{{
					ID: "p", Type: "openai-compatible", Default: true, BaseURL: upstream.URL, AuthType: "none",
					RequestCompression: tc.compression,
					Models:             []ProviderModelConfig{{PublicID: "m", Endpoints: []string{"/chat/completions"}}},
				}},
			}))
			if err != nil {
				t.Fatal(err)
			}
			h.retryBaseDelay = 1
			request, _ := json.Marshal(map[string]any{"model": "m", "messages": []any{map[string]any{"role": "user", "content": tc.content}}})
			for range 2 {
				recorder := httptest.NewRecorder()
				h.HandleOpenAIChatCompletions(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(request)))
				if recorder.Code == http.StatusOK {
					break
				}
			}
			if len(bodies) != 2 {
				t.Fatalf("upstream requests = %d, want a rejected attempt and a second one", len(bodies))
			}
			for index, body := range bodies {
				var got struct {
					Messages []struct{ Content string } `json:"messages"`
				}
				if err := json.Unmarshal(body, &got); err != nil || len(got.Messages) != 1 || got.Messages[0].Content != tc.content {
					t.Fatalf("attempt %d body changed in transit: %v", index, err)
				}
				if encodings[index] != tc.wantEncoding {
					t.Fatalf("attempt %d Content-Encoding = %q, want %q", index, encodings[index], tc.wantEncoding)
				}
			}
		})
	}
}

func TestProviderRequestCompressionConfig(t *testing.T) {
	for _, tc := range []struct {
		kind, value string
		wantErr     bool
	}{
		{"openai-compatible", "zstd", false},
		{"anthropic-compatible", "gzip", false},
		{"openai-compatible", "br", true},
		{"copilot", "zstd", true},
		{"azure-openai", "gzip", true},
	} {
		provider := ProviderConfig{ID: "p", Type: tc.kind, RequestCompression: tc.value}
		if tc.kind != "copilot" {
			provider.BaseURL = "https://example.com/openai/v1"
			provider.APIKey = "key"
			provider.Models = []ProviderModelConfig{{PublicID: "m"}}
		}
		_, strictErr := validateAndNormalizeProvidersConfig(ProvidersConfig{SchemaVersion: 2, Providers: []ProviderConfig{provider}})
		_, runtimeErr := buildProviderRuntime(provider, "https://example.com", nil)
		for _, err := range []error{strictErr, runtimeErr} {
			if (err != nil) != tc.wantErr || err != nil && !strings.Contains(err.Error(), "request_compression") {
				t.Errorf("%s with %q: error = %v, want error %t", tc.kind, tc.value, err, tc.wantErr)
			}
		}
	}
}

func TestProviderRequestCompressionSkipsIncompressibleBody(t *testing.T) {
	var random bytes.Buffer
	encoder, err := zstd.NewWriter(&random)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 40_000 {
		_, _ = encoder.Write([]byte{byte(i * i), byte(i >> 3 * 7), byte(i * 31 >> 5)})
	}
	if err := encoder.Close(); err != nil {
		t.Fatal(err)
	}
	for _, compression := range []providerRequestCompression{providerRequestCompressionGzip, providerRequestCompressionZstd} {
		body, compressed, err := compression.compress(random.Bytes())
		if err != nil || len(body) > random.Len() || !compressed && !bytes.Equal(body, random.Bytes()) {
			t.Errorf("%s: %d bytes from %d, compressed %t, error %v", compression, len(body), random.Len(), compressed, err)
		}
	}
}

func BenchmarkProviderRequestCompression(b *testing.B) {
	body := bytes.Repeat([]byte("func handle(w http.ResponseWriter) {\n\tfmt.Fprintf(w, \"value %d\", 42)\n}\n"), 50_000)
	for _, compression := range []providerRequestCompression{providerRequestCompressionGzip, providerRequestCompressionZstd} {
		b.Run(string(compression), func(b *testing.B) {
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				if _, compressed, err := compression.compress(body); err != nil || !compressed {
					b.Fatalf("compressed %t, error %v", compressed, err)
				}
			}
		})
	}
}
