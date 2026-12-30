package logger

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestNilLoggerWarnIsNoop(t *testing.T) {
	var log *Logger
	log.Warn("ignored", F("field", "value"))
}

func TestParseLevelIgnoresCaseAndWhitespace(t *testing.T) {
	for input, want := range map[string]Level{
		"debug": LevelDebug, "DEBUG": LevelDebug, " Warn ": LevelWarn, "warning": LevelWarn,
		"Error": LevelError, "INFO": LevelInfo, "": LevelInfo, "unknown": LevelInfo,
	} {
		if got := ParseLevel(input); got != want {
			t.Errorf("ParseLevel(%q) = %v, want %v", input, got, want)
		}
	}
}

func TestLoggerKeepsEntriesWithUnencodableFields(t *testing.T) {
	var out bytes.Buffer
	NewWithWriter(LevelInfo, &out).Warn("ratio", F("value", math.NaN()), F("model", "gpt"))
	var entry map[string]any
	if err := json.Unmarshal(out.Bytes(), &entry); err != nil {
		t.Fatalf("log entry was lost: %v (%q)", err, out.String())
	}
	if entry["msg"] != "ratio" || entry["value"] != "NaN" || entry["model"] != "gpt" {
		t.Fatalf("entry = %v", entry)
	}
}

func TestLoggerWritesURLsWithoutHTMLEscapes(t *testing.T) {
	var out bytes.Buffer
	NewWithWriter(LevelInfo, &out).Info("open", F("url", "https://example.com/?a=1&b=<2>"))
	if !strings.Contains(out.String(), "https://example.com/?a=1&b=<2>") {
		t.Fatalf("log line = %q", out.String())
	}
}

func TestLoggerKeepsEntriesWithCyclicFields(t *testing.T) {
	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	var out bytes.Buffer
	NewWithWriter(LevelInfo, &out).Info("cycle", F("value", cyclic), F("callback", func() {}))
	var entry map[string]any
	if err := json.Unmarshal(out.Bytes(), &entry); err != nil {
		t.Fatalf("log entry was lost: %v (%q)", err, out.String())
	}
	if entry["msg"] != "cycle" || entry["value"] != "<unencodable map[string]interface {}>" || entry["callback"] != "<unencodable func()>" {
		t.Fatalf("entry = %v", entry)
	}
}
