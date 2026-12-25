package proxy

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

func compactChunkTestSize(t *testing.T, fields map[string]json.RawMessage, chunk []json.RawMessage, chunkIndex int) int {
	t.Helper()
	_, size, err := compactHistoricalChunkFitsBodySize(fields, chunk, chunkIndex, 1)
	if err != nil {
		t.Fatal(err)
	}
	return size
}

func compactChunkTestFields() map[string]json.RawMessage {
	return map[string]json.RawMessage{
		"model":    json.RawMessage(`"<m>"`),
		"metadata": json.RawMessage(`{ "k" : "<v>&" }`),
		"input":    json.RawMessage(`["ignored"]`),
	}
}

func TestSplitCompactInputAsHistoricalChunks_FillsEveryChunk(t *testing.T) {
	texts := map[string]string{
		"ascii":        "abcdefgh ",
		"html":         "<b>&amp;</b>",
		"escapes":      `\u003c \"q\" \\ \n \t \u2028`,
		"line_seps":    "\u2028\u2029",
		"multibyte":    "é世😀\ufffd",
		"invalid_utf8": "a\xff\xc3b\xe2\x82",
	}
	fields := compactChunkTestFields()
	for name, text := range texts {
		t.Run(name, func(t *testing.T) {
			var input []json.RawMessage
			for i := range 260 {
				input = append(input, json.RawMessage(fmt.Sprintf(` { "n" : %d , "text" : "%s" } `, i, strings.Repeat(text, i%17))))
			}
			empty := compactChunkTestSize(t, fields, []json.RawMessage{json.RawMessage(`0`)}, 1)
			longest := 0
			for _, item := range input {
				longest = max(longest, compactChunkTestSize(t, fields, []json.RawMessage{item}, 100)-empty)
			}
			maxBodySize := empty + longest + 8
			chunks, split, expanded, err := splitCompactInputAsHistoricalChunksByBodySize(fields, input, maxBodySize)
			if err != nil {
				t.Fatal(err)
			}
			if split || expanded != len(input) {
				t.Fatalf("split=%v expanded=%d, want false and %d", split, expanded, len(input))
			}
			if len(chunks) < 100 {
				t.Fatalf("got %d chunks, want three-digit chunk numbers", len(chunks))
			}
			flat := flattenCompactChunks(chunks)
			if len(flat) != len(input) {
				t.Fatalf("got %d items, want %d", len(flat), len(input))
			}
			for i := range input {
				if string(flat[i]) != string(input[i]) {
					t.Fatalf("item %d changed", i)
				}
			}
			for i, chunk := range chunks {
				if size := compactChunkTestSize(t, fields, chunk, i+1); size > maxBodySize {
					t.Fatalf("chunk %d is %d bytes, limit %d", i+1, size, maxBodySize)
				}
				if i+1 == len(chunks) {
					break
				}
				extended := append(append([]json.RawMessage(nil), chunk...), chunks[i+1][0])
				if size := compactChunkTestSize(t, fields, extended, i+1); size <= maxBodySize {
					t.Fatalf("chunk %d stopped early: next item gives %d bytes, limit %d", i+1, size, maxBodySize)
				}
			}
		})
	}
}

func TestSplitCompactInputAsHistoricalChunks_ExactLimit(t *testing.T) {
	fields := compactChunkTestFields()
	pair := []json.RawMessage{json.RawMessage(`{"text":"<é\u2028>"}`), json.RawMessage(`{"text":"&\"\\"}`)}
	size := compactChunkTestSize(t, fields, pair, 1)
	for limit, want := range map[int]int{size: 1, size - 1: 2} {
		chunks, split, _, err := splitCompactInputAsHistoricalChunksByBodySize(fields, pair, limit)
		if err != nil || split || len(chunks) != want {
			t.Fatalf("limit %d: chunks=%d split=%v err=%v, want %d whole chunks", limit, len(chunks), split, err, want)
		}
	}
	chunks, split, expanded, err := splitCompactInputAsHistoricalChunksByBodySize(fields, nil, size)
	if err != nil || split || expanded != 0 || len(chunks) != 0 {
		t.Fatalf("empty input: chunks=%d split=%v expanded=%d err=%v", len(chunks), split, expanded, err)
	}
}

func TestSplitCompactInputAsHistoricalChunks_FillsOversizedItemPieces(t *testing.T) {
	fields := compactChunkTestFields()
	for _, text := range []string{"plain ", "<&>", "é世😀\u2028", `\"\\`} {
		item := json.RawMessage(`"` + strings.Repeat(text, 3000) + `"`)
		maxBodySize := compactChunkTestSize(t, fields, []json.RawMessage{json.RawMessage(`0`)}, 1) + 1500
		chunks, split, _, err := splitCompactInputAsHistoricalChunksByBodySize(fields, []json.RawMessage{item}, maxBodySize)
		if err != nil || !split || len(chunks) < 10 {
			t.Fatalf("chunks=%d split=%v err=%v, want at least 10 pieces", len(chunks), split, err)
		}
		pieces := make([]string, len(chunks))
		for i, chunk := range chunks {
			var message struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			}
			if err := json.Unmarshal(chunk[0], &message); err != nil {
				t.Fatal(err)
			}
			_, pieces[i], _ = strings.Cut(message.Content[0].Text, "\n")
			if size := compactChunkTestSize(t, fields, chunk, i+1); size > maxBodySize {
				t.Fatalf("piece %d is %d bytes, limit %d", i+1, size, maxBodySize)
			}
		}
		if strings.Join(pieces, "") != string(item) {
			t.Fatal("pieces do not rebuild the original item")
		}
		for i := range len(pieces) - 1 {
			_, width := utf8.DecodeRuneInString(pieces[i+1])
			extended, err := oversizedCompactInputChunkRawMessage(pieces[i]+pieces[i+1][:width], i+1)
			if err != nil {
				t.Fatal(err)
			}
			if size := compactChunkTestSize(t, fields, []json.RawMessage{extended}, i+1); size <= maxBodySize {
				t.Fatalf("piece %d stopped early: next rune gives %d bytes, limit %d", i+1, size, maxBodySize)
			}
		}
	}
}

func TestLargestJSONEncodedPrefixLen_MatchesExhaustiveSearch(t *testing.T) {
	for _, text := range []string{"", "plain text", "<&>\"\\\n\x01", "é世😀\u2028\ufffd", "a\xff\xc3b\xe2\x82", "a\x80\x80\x80\x80b", "\x80\x80é"} {
		for encodings := 1; encodings <= 2; encodings++ {
			for limit := -1; limit <= 160; limit++ {
				want := 0
				for probe := 1; probe <= len(text); probe++ {
					end := utf8SafePrefixLen(text, probe)
					if end == 0 {
						_, end = utf8.DecodeRuneInString(text)
					}
					size, err := jsonEncodedTextSize(text[:end], encodings)
					if err != nil {
						t.Fatal(err)
					}
					if size <= limit {
						want = max(want, end)
					}
				}
				got, err := largestJSONEncodedPrefixLen(text, limit, encodings)
				if err != nil || got != want {
					t.Fatalf("text %q encodings %d limit %d: got %d, %v, want %d", text, encodings, limit, got, err, want)
				}
			}
		}
	}
}

func compactChunkTestInput(items, totalBytes int) []json.RawMessage {
	input := make([]json.RawMessage, items)
	text := strings.Repeat("a <b> & c ", totalBytes/items/10)
	for i := range input {
		input[i], _ = json.Marshal(map[string]any{"type": "function_call_output", "call_id": fmt.Sprintf("call_%d", i), "output": text})
	}
	return input
}

func TestSplitCompactInputAsHistoricalChunks_AllocatesLinearly(t *testing.T) {
	fields := compactChunkTestFields()
	for _, items := range []int{1, 400} {
		input := compactChunkTestInput(items, 1<<20)
		size := rawMessagesSize(input)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		chunks, _, _, err := splitCompactInputAsHistoricalChunksByBodySize(fields, input, size*3/4)
		runtime.ReadMemStats(&after)
		if err != nil || len(chunks) < 2 {
			t.Fatalf("items=%d: chunks=%d err=%v", items, len(chunks), err)
		}
		if allocated := after.TotalAlloc - before.TotalAlloc; allocated > uint64(size)*40 {
			t.Fatalf("items=%d: allocated %d bytes for %d bytes of input", items, allocated, size)
		}
	}
}

func BenchmarkSplitCompactInputAsHistoricalChunks(b *testing.B) {
	fields := compactChunkTestFields()
	for _, items := range []int{1, 250, 1000} {
		b.Run(fmt.Sprintf("items=%d", items), func(b *testing.B) {
			input := compactChunkTestInput(items, 6<<20)
			b.SetBytes(int64(rawMessagesSize(input)))
			b.ReportAllocs()
			for b.Loop() {
				if _, _, _, err := splitCompactInputAsHistoricalChunksByBodySize(fields, input, compactUpstreamChunkBodySize); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
