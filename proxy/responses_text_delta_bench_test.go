package proxy

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
)

func BenchmarkResponsesTextDeltaRewriters(b *testing.B) {
	stable := string(benchmarkResponsesChatTextFixture(2048))
	events := strings.Split(stable, "\n\n")
	for i, event := range events {
		if strings.HasPrefix(event, "event: response.output_text.delta\n") {
			events[i] = strings.Replace(event, "msg_bench_text", fmt.Sprintf("msg_%032x", i), 1)
		}
	}
	rotating := strings.Join(events, "\n\n")
	req, _ := http.NewRequest(http.MethodPost, "http://localhost/", nil)
	req = withResponsesCitationSources(req, providerEndpointResponses, nil)
	for _, tc := range []struct {
		name, stream string
		fragmented   bool
	}{
		{"stable", stable, false}, {"rotating", rotating, false}, {"fragmented", stable, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(tc.stream)))
			b.ReportAllocs()
			read := func() io.ReadCloser {
				resp := responsesItemIDTestResponse(tc.stream)
				if tc.fragmented {
					resp.Body = io.NopCloser(iotest.OneByteReader(resp.Body))
				}
				normalizeCopilotResponsesItemIDs(resp, providerEndpointResponses)
				normalizeResponsesCitationMarkers(req, resp)
				return resp.Body
			}
			body := read()
			got, err := io.ReadAll(body)
			_ = body.Close()
			if err != nil || string(got) != stable {
				b.Fatalf("normalized stream mismatch (%d bytes): %v", len(got), err)
			}
			for b.Loop() {
				body := read()
				n, err := io.Copy(io.Discard, body)
				_ = body.Close()
				if err != nil || n != int64(len(stable)) {
					b.Fatal(n, err)
				}
			}
		})
	}
}
