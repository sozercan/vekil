package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestScanResponsesTextDelta(t *testing.T) {
	const plain = `{"type":"response.output_text.delta","output_index":2,"content_index":3,"delta":"世界","sequence_number":5,"item_id":"msg_a","obfuscation":"x"}`
	d, ok := scanResponsesTextDelta([]byte(plain))
	if !ok || d.outputIndex != 2 || d.contentIndex != 3 || string(d.itemID) != `"msg_a"` || string(d.text) != "世界" {
		t.Fatalf("delta = %+v, ok = %v", d, ok)
	}
	for _, field := range strings.Split(plain[1:len(plain)-1], ",") {
		if _, ok := scanResponsesTextDelta([]byte(plain[:len(plain)-1] + "," + field + "}")); ok {
			t.Errorf("accepted duplicate %s", field)
		}
	}
	for _, bad := range []string{
		plain + `{}`, plain[:len(plain)-1], plain[:len(plain)-1] + `,}`,
		strings.Replace(plain, `"delta"`, `"d\u0065lta"`, 1),
		strings.Replace(plain, `"delta"`, `"Delta"`, 1),
		strings.Replace(plain, `世界`, `\u4e16`, 1),
		strings.Replace(plain, `世界`, "\xff", 1),
		strings.Replace(plain, `"世界"`, `null`, 1),
		strings.Replace(plain, `"msg_a"`, `{"id":"a","id":"b"}`, 1),
		plain[:len(plain)-1] + `,"logprobs":[]}`,
		plain[:len(plain)-1] + `,"item":{"id":"rotate"}}`,
	} {
		if _, ok := scanResponsesTextDelta([]byte(bad)); ok {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, index := range []string{`null`, `-1`, `-0`, `0.0`, `1e1`, `01`, `"3"`, `9223372036854775808`} {
		if _, ok := scanResponsesTextDelta([]byte(strings.Replace(plain, `:3`, ":"+index, 1))); ok {
			t.Errorf("accepted content_index %s", index)
		}
	}
}

func TestResponsesTextDeltaRewriters(t *testing.T) {
	const ambiguous = `{"type":"response.output_text.delta","output_index":1,"delta":"ignore","item_id":"rotating","sequence_number":5,"sequence_number":5}`
	const marker = "citeturn0search9"
	const prefix = "A界🙂"
	end := utf8.RuneCountInString(prefix + marker + "!")
	stream := responsesItemIDTestStream(
		`{"type":"response.output_item.added","output_index":1,"item":{"id":"msg-1"}}`,
		ambiguous,
		`{"type":"response.output_text.delta","output_index":1,"delta":"`+prefix+`","item_id":"rotating"}`,
		citationTestDelta("citeturn"),
		citationTestDelta("0"),
		citationTestDelta("search9!"),
		fmt.Sprintf(`{"type":"response.output_text.annotation.added","output_index":1,"annotation":{"start_index":3,"end_index":%d}}`, end),
	)
	req, resp := citationTestResponse(t, stream)
	normalizeCopilotResponsesItemIDs(resp, providerEndpointResponses)
	events := citationTestEvents(t, req, resp)
	if len(events) != 7 || events[1].Data != ambiguous {
		t.Fatalf("unexpected events: %+v", events)
	}
	if got := citationTestEventField(t, events[2], "item_id"); got != "msg-1" {
		t.Fatalf("item_id = %q", got)
	}
	var text string
	for _, event := range events[2:6] {
		text += citationTestEventField(t, event, "delta")
	}
	if text != prefix+"!" {
		t.Fatalf("text = %q", text)
	}
	if got := citationTestRange(t, events[6], "annotation"); got != [2]int{3, 4} {
		t.Fatalf("annotation = %v", got)
	}
}

func FuzzScanResponsesTextDelta(f *testing.F) {
	f.Add(citationTestDelta("🌍"))
	f.Add(`{"output_index":0,"delta":"","type":"response.output_text.delta"}`)
	f.Fuzz(func(t *testing.T, input string) {
		data := []byte(input)
		d, ok := scanResponsesTextDelta(data)
		if !ok {
			return
		}
		var event map[string]json.RawMessage
		if validateUnambiguousResponsesJSON(data) != nil || json.Unmarshal(data, &event) != nil {
			t.Fatal("fast path accepted invalid or ambiguous JSON")
		}
		key, ok := citationEventTextKey(event)
		var text string
		if !ok || key.outputIndex != d.outputIndex || key.contentIndex != d.contentIndex ||
			!bytes.Equal(event["item_id"], d.itemID) || rawJSONString(event["type"]) != "response.output_text.delta" ||
			json.Unmarshal(event["delta"], &text) != nil || text != string(d.text) {
			t.Fatalf("delta %+v differs from %s", d, data)
		}
	})
}
