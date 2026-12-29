package proxy

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func FuzzChatOverResponsesBorrowedFields(f *testing.F) {
	for _, seed := range []string{
		`{}`,
		` { "model": "gpt", "messages": [{"role":"user","content":"a\nb"}], "stream": false, "temperature": -1.25e+2 } `,
		`{"a":null,"A":true,"λ":{"x":1,"x":2}}`,
		`{"\u006dodel":"gpt"}`,
		`{"role":1,"role":2}`,
		`{"role":1,"\u0072ole":2}`,
		`{"role":1,"role":}`,
		`{"a":[1,]}`,
		`{"a":01}`,
		`{"a":"\x"}`,
		`{"a":1} {}`,
		`[]`,
		"{\"\xff\":1}",
		`{"a":` + strings.Repeat("[", maxFastRawJSONNestingDepth) + `0` + strings.Repeat("]", maxFastRawJSONNestingDepth) + `}`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		want, wantErr := decodeChatJSONObject(body, "messages[0]")
		got, gotErr := borrowChatJSONFields(body, "messages[0]")
		if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(gotErr, wantErr) {
			t.Fatalf("borrowed = (%q, %#v), decoded = (%q, %#v)", got, gotErr, want, wantErr)
		}
	})
}

func TestChatOverResponsesBorrowsOnlyDuringTranslation(t *testing.T) {
	body := []byte(`{"model":"gpt","messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"Read","parameters":{"properties":{"limit":{"default":42}}}}}]}`)
	original := bytes.Clone(body)
	fields, err := borrowChatJSONFields(body, "")
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range fields {
		start := bytes.Index(body, value)
		if len(value) == 0 || start < 0 || cap(value) != len(value) || &value[0] != &body[start] {
			t.Fatalf("%s is not a capacity-limited view of the input", name)
		}
	}
	plan, err := translateChatRequestToResponses(body, responsesChatRequestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, original) {
		t.Fatal("translation mutated its input")
	}
	translated := bytes.Clone(plan.Body)
	clear(body)
	if !bytes.Equal(plan.Body, translated) || string(plan.ReplayToolDefaults["Read"]["limit"]) != "42" {
		t.Fatal("request plan did not retain independent output and replay defaults")
	}
}
