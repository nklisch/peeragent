package agypool

import "testing"

// Port discovery keeps only what the reader dials.
func TestDiscoveryKeepsOnly127001(t *testing.T) {
	for hex, want := range map[string]bool{
		"0100007F":                         true,  // 127.0.0.1
		"0200007F":                         false, // 127.0.0.2
		"00000000000000000000000001000000": false, // ::1
		"0000000000000000FFFF00000100007F": true,  // ::ffff:127.0.0.1
		"00000000":                         false,
	} {
		if got := dialedHex(hex); got != want {
			t.Fatalf("%s: %v", hex, got)
		}
	}
}
