package modem

import "testing"

// TestNewFlowControlDefaulting pins the flow-control resolution New()
// applies: an unset (zero-value) FlowControl resolves to FlowHardware so
// real modem lines get RTS/CTS without the operator opting in, while an
// explicit FlowNone is preserved verbatim for PTY/tcpser rigs.
func TestNewFlowControlDefaulting(t *testing.T) {
	cases := []struct {
		name string
		in   FlowControl
		want FlowControl
	}{
		{"unset_resolves_to_hardware", FlowDefault, FlowHardware},
		{"explicit_hardware_preserved", FlowHardware, FlowHardware},
		{"explicit_none_preserved", FlowNone, FlowNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := New(Config{Device: "/dev/null", FlowControl: tc.in})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if got := m.config.FlowControl; got != tc.want {
				t.Fatalf("FlowControl = %q, want %q", got, tc.want)
			}
		})
	}
}
