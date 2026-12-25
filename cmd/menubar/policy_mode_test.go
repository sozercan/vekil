package main

import (
	"testing"

	"github.com/sozercan/vekil/proxy"
)

func TestMenubarPolicyRoutingModeHonorsExplicitEnvironmentOverride(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  proxy.PolicyRoutingMode
	}{
		{name: "empty follows config", value: "", want: proxy.PolicyRoutingModeConfig},
		{name: "blank follows config", value: "  ", want: proxy.PolicyRoutingModeConfig},
		{name: "config", value: "config", want: proxy.PolicyRoutingModeConfig},
		{name: "off", value: "off", want: proxy.PolicyRoutingModeOff},
		{name: "observe", value: "observe", want: proxy.PolicyRoutingModeObserve},
		{name: "enforce", value: "enforce", want: proxy.PolicyRoutingModeEnforce},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("POLICY_ROUTING_MODE", tc.value)
			mode, err := menubarPolicyRoutingMode()
			if err != nil {
				t.Fatalf("menubarPolicyRoutingMode() error = %v", err)
			}
			if mode != tc.want {
				t.Fatalf("menubarPolicyRoutingMode() = %q, want %q", mode, tc.want)
			}
		})
	}
}

func TestMenubarPolicyRoutingModeRejectsInvalidEnvironmentOverride(t *testing.T) {
	t.Setenv("POLICY_ROUTING_MODE", "sometimes")
	if _, err := menubarPolicyRoutingMode(); err == nil {
		t.Fatal("menubarPolicyRoutingMode() error = nil, want invalid mode error")
	}
}
