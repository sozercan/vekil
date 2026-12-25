package proxy

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func splitCompactInputByMeasuringWholeChunks(t testing.TB, fields map[string]json.RawMessage, input []json.RawMessage, maxBodySize int) [][]json.RawMessage {
	t.Helper()
	fits := func(chunk []json.RawMessage, index int) bool {
		ok, _, err := compactHistoricalChunkFitsBodySize(fields, chunk, index, maxBodySize)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	var chunks [][]json.RawMessage
	var current []json.RawMessage
	for _, item := range input {
		if candidate := append(current[:len(current):len(current)], item); fits(candidate, len(chunks)+1) {
			current = candidate
			continue
		}
		if len(current) > 0 {
			chunks = append(chunks, current)
			current = nil
		}
		if fits([]json.RawMessage{item}, len(chunks)+1) {
			current = []json.RawMessage{item}
			continue
		}
		parts, err := splitOversizedCompactInputItemForHistoricalChunks(fields, item, len(chunks)+1, maxBodySize)
		if err != nil {
			t.Fatal(err)
		}
		for _, part := range parts {
			chunks = append(chunks, []json.RawMessage{part})
		}
	}
	if len(current) > 0 {
		chunks = append(chunks, current)
	}
	return chunks
}

func TestSplitCompactInputAsHistoricalChunksMatchesWholeChunkMeasurement(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	fragments := []string{"plain", `"quoted"`, `\path\`, "<b>&</b>", "\n\t\x01", "\u2028\u2029", "héllo 世界 😀", "\xff\xfe"}
	fields := map[string]json.RawMessage{"model": json.RawMessage(`"m"`), "metadata": json.RawMessage(`{ "a" : "<x>" }`)}
	fixed, err := compactHistoricalEmptyChunkBodySize(fields, 1)
	if err != nil {
		t.Fatal(err)
	}
	for round := range 40 {
		input := make([]json.RawMessage, 1+random.IntN(30))
		for i := range input {
			text := strings.Repeat(fragments[random.IntN(len(fragments))], 1+random.IntN(40))
			switch random.IntN(3) {
			case 0:
				input[i] = json.RawMessage(fmt.Sprintf("{ \"text\" : %q,\n \"n\": %d }", strings.ToValidUTF8(text, "?"), i))
			default:
				encoded, err := compactTextInputRawMessage(text)
				if err != nil {
					t.Fatal(err)
				}
				input[i] = encoded
			}
			if !json.Valid(input[i]) {
				input[i] = json.RawMessage(`"replacement"`)
			}
		}
		limit := fixed + 600 + random.IntN(3000)
		got, _, _, err := splitCompactInputAsHistoricalChunksByBodySize(fields, input, limit)
		if err != nil {
			t.Fatal(err)
		}
		if want := splitCompactInputByMeasuringWholeChunks(t, fields, input, limit); !reflect.DeepEqual(got, want) {
			t.Fatalf("round %d limit %d: got %d chunks, want %d with identical items", round, limit, len(got), len(want))
		}
	}
}

func TestLargestOversizedCompactInputChunkLenIsMaximal(t *testing.T) {
	random := rand.New(rand.NewPCG(3, 4))
	fragments := []string{"plain ", `"quoted"`, `\\path\\`, "<b>&</b>", "\n\t\x01", "\u2028\u2029", "héllo 世界 😀", "\xff\xfe", "\xe4\xb8"}
	fields := map[string]json.RawMessage{"model": json.RawMessage(`"m"`)}
	bodySize := func(text string, historical bool) int {
		message, err := oversizedCompactInputChunkRawMessage(text, 1)
		if err != nil {
			t.Fatal(err)
		}
		input := []json.RawMessage{message}
		if historical {
			if input, err = compactHistoricalChunkInput(input, 2); err != nil {
				t.Fatal(err)
			}
		}
		body, err := marshalCompactResponsesRequest(fields, input)
		if err != nil {
			t.Fatal(err)
		}
		return len(body)
	}
	for round := range 60 {
		var builder strings.Builder
		for builder.Len() < 1000+random.IntN(200_000) {
			builder.WriteString(strings.Repeat(fragments[random.IntN(len(fragments))], 1+random.IntN(200)))
		}
		text := builder.String()
		for _, historical := range []bool{false, true} {
			empty := bodySize("", historical)
			limit := empty - 5 + random.IntN(2*len(text))
			var got int
			var err error
			if historical {
				got, err = largestOversizedCompactInputHistoricalChunkLen(fields, text, 1, 2, limit)
			} else {
				got, err = largestOversizedCompactInputChunkLen(fields, text, 1, limit)
			}
			if err != nil {
				t.Fatal(err)
			}
			if got > 0 && bodySize(text[:got], historical) > limit {
				t.Fatalf("round %d historical=%v: prefix %d exceeds limit %d", round, historical, got, limit)
			}
			if got < len(text) {
				_, width := utf8.DecodeRuneInString(text[got:])
				if bodySize(text[:got+width], historical) <= limit {
					t.Fatalf("round %d historical=%v: prefix %d is not maximal for limit %d", round, historical, got, limit)
				}
			}
		}
	}
}

func BenchmarkSplitCompactInputAsHistoricalChunks(b *testing.B) {
	fields := map[string]json.RawMessage{"model": json.RawMessage(`"m"`)}
	input := make([]json.RawMessage, 1000)
	for i := range input {
		message, err := compactTextInputRawMessage(strings.Repeat("history \"line\"\n", 270))
		if err != nil {
			b.Fatal(err)
		}
		input[i] = message
	}
	b.SetBytes(int64(rawMessagesSize(input)))
	b.ReportAllocs()
	for b.Loop() {
		if _, _, _, err := splitCompactInputAsHistoricalChunksByBodySize(fields, input, 2<<20); err != nil {
			b.Fatal(err)
		}
	}
}
