package server

import (
	"reflect"
	"testing"
)

func TestEnvironmentOptionsReportInvalidValues(t *testing.T) {
	t.Setenv("STREAMING_UPSTREAM_TIMEOUT", "soon")
	t.Setenv("RESPONSES_WS_ENABLED", "maybe")
	t.Setenv("COMPACT_UPSTREAM_MAX_ATTEMPTS", "many")
	t.Setenv("RESPONSES_WS_TURN_STATE_DELTA", "true")
	got := map[string]string{}
	EnvironmentOptions(func(name, value string) { got[name] = value })
	want := map[string]string{"STREAMING_UPSTREAM_TIMEOUT": "soon", "RESPONSES_WS_ENABLED": "maybe", "COMPACT_UPSTREAM_MAX_ATTEMPTS": "many"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("invalid settings = %v, want %v", got, want)
	}
}
