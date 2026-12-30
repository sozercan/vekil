package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseServeEnvFileAcceptsUTF8ByteOrderMark(t *testing.T) {
	got, err := parseServeEnvFile(strings.NewReader("\ufeffPORT=8080\r\nLOG_LEVEL=debug\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := [][2]string{{"PORT", "8080"}, {"LOG_LEVEL", "debug"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if _, err := parseServeEnvFile(strings.NewReader("A=1\n\ufeffB=2\n")); err == nil {
		t.Fatal("byte order mark after the first line was accepted")
	}
}
