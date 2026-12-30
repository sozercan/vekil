package proxy

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestCompactionInputSkipsUnrelatedTypes(t *testing.T) {
	for _, tc := range []struct{ itemType, input string }{
		{"compaction", `[{"type":"context_compaction"},{"type":"compaction_trigger"}]`},
		{"context_compaction", `[{"type":"compaction"}]`},
		{"compaction", `[{"output":"explain compaction and \"compaction\" in this source"}]`},
		{"context_compaction", `[{"output":"if n \u003c limit { return context_compaction(n) }"}]`},
	} {
		if _, ok := decodeCompactionInput(json.RawMessage(tc.input), tc.itemType); ok {
			t.Errorf("decoded %s for %q", tc.input, tc.itemType)
		}
	}
}

func TestCompactionPrefilterPreservesNestedAndDuplicateFields(t *testing.T) {
	for _, tc := range []struct {
		name, token   string
		rewrite       func([]byte) ([]byte, int)
		rewriteFields func(map[string]json.RawMessage) (map[string]json.RawMessage, int)
	}{
		{"synthetic", `co\u006Dpaction`, rewriteSyntheticCompactionRequest, rewriteSyntheticCompactionRequestFields},
		{"context", `context\u005fcompaction`, sanitizeContextCompactionRequest, sanitizeContextCompactionRequestFields},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := `[{"nested":[{"type":"message","t\u0079pe":"` + tc.token + `","encrypted_content":"saved summary"}]}]`
			body := []byte(`{"input":[],"in\u0070ut":` + input + `,"previous_response_id":"resp-vekil-compact-1"}`)
			got, count := tc.rewrite(body)
			if count != 1 || !bytes.Contains(got, []byte(proxyCompactionContextIntro)) || !bytes.Contains(got, []byte("saved summary")) {
				t.Fatalf("rewrote %d items: %s", count, got)
			}
			fields, count := tc.rewriteFields(map[string]json.RawMessage{"input": json.RawMessage(input)})
			if count != 1 || !bytes.Contains(got, fields["input"]) {
				t.Fatalf("field rewrite disagrees with body: %d items, %s", count, fields["input"])
			}
			if _, reset := resetSyntheticCompactionResponseLineage(body); reset != (tc.name == "synthetic") {
				t.Fatalf("lineage reset = %v", reset)
			}
			shadowed := []byte(`{"input":` + input + `,"input":[{"type":"` + tc.token + `","type":"message","encrypted_content":"saved summary"}]}`)
			if got, n := tc.rewrite(shadowed); n != 0 || !bytes.Equal(got, shadowed) {
				t.Fatalf("rewrote shadowed item: %s", got)
			}
		})
	}
}
