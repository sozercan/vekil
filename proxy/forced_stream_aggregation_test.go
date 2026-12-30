package proxy

import (
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
)

func TestForcedStreamAggregationMatchesProgressTracking(t *testing.T) {
	const partial = `data: {"choices":[{"index":0,"delta":{"content":"hello"}}],"usage":null}` + "\r\n\r\n"
	const done = "data: [DONE]"
	for name, stream := range map[string]string{
		"tool and usage": nativeChatAccountingStream(),
		"unknown event":  partial + "event: vendor\ndata: ignored\n\n" + done,
		"null delta":     partial + `data: {"choices":[{"index":0,"delta":null}]}` + "\n\n" + done,
		"late error":     partial + "event: error\ndata: " + `{"error":{"message":"stopped","code":"rate_limit_exceeded"}}` + "\n\n" + done,
		"truncated":      partial,
	} {
		t.Run(name, func(t *testing.T) {
			want, _, wantErr := aggregateStreamToResponseWithProgress(io.NopCloser(strings.NewReader(stream)))
			got, err := aggregateStreamToResponse(io.NopCloser(iotest.OneByteReader(strings.NewReader(stream))))
			if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(err, wantErr) {
				t.Fatalf("without progress: %+v, %v; with progress: %+v, %v", got, err, want, wantErr)
			}
		})
	}
}

func TestForcedStreamAggregationRejectsMalformedChunks(t *testing.T) {
	for _, data := range []string{
		`null`, `[]`, `42`, `"chunk"`, `{"choices":`, `{} {}`,
		`{"choices":[null]}`, `{"choices":[{"index":null}]}`, `{"choices":[{"index":-1}]}`,
		`{"choices":[{"delta":{"content":false}}]}`, `{"usage":{"total_tokens":"bad"}}`,
	} {
		got, err := aggregateStreamToResponse(buildSSEStream(`{"choices":[{"delta":{"content":"partial"}}]}`, data, "[DONE]"))
		if got != nil || !errors.Is(err, errOpenAIStreamMalformedChunk) {
			t.Errorf("chunk %s: got %+v, %v; want malformed chunk and no response", data, got, err)
		}
	}
}

func BenchmarkForcedStreamAggregation(b *testing.B) {
	const delta = `data: {"id":"chat","object":"chat.completion.chunk","created":1000,"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"text"},"finish_reason":null}],"usage":null}` + "\n\n"
	const end = `data: {"choices":[],"usage":{"total_tokens":42}}` + "\n\ndata: [DONE]\n\n"
	for _, n := range []int{16, 512} {
		stream := strings.Repeat(delta, n) + end
		b.Run(fmt.Sprintf("deltas=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(stream)))
			for b.Loop() {
				resp, err := aggregateStreamToResponse(io.NopCloser(strings.NewReader(stream)))
				if err != nil || len(resp.Choices) != 1 || len(resp.Choices[0].Message.Content) != 4*n+2 || resp.Usage == nil || resp.Usage.TotalTokens != 42 {
					b.Fatalf("response = %+v, error = %v", resp, err)
				}
			}
		})
	}
}
