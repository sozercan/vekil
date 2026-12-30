package logger

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestLoggerLevelFilteringAndErrField(t *testing.T) {
	var out bytes.Buffer
	log := NewWithWriter(LevelError, &out)
	log.Debug("hidden")
	log.Info("hidden")
	log.Warn("hidden")
	if out.Len() != 0 {
		t.Fatalf("filtered entries were written: %q", out.String())
	}
	log.Error("shown", Err(errors.New("boom")))
	if !strings.Contains(out.String(), `"error":"boom"`) || !strings.Contains(out.String(), `"level":"error"`) {
		t.Fatalf("error entry = %q", out.String())
	}
}
