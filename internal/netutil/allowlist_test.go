package netutil

import "testing"

func TestCIDRNormalizationAndAddressBoundaries(t *testing.T) {
	ranges, err := NormalizeCIDRs([]string{" ::ffff:192.0.2.5/120 ", "192.0.2.0/24", "2001:db8::ff/128"})
	if err != nil || len(ranges) != 2 || ranges[0] != "192.0.2.0/24" {
		t.Fatal(ranges, err)
	}
	for ip, want := range map[string]bool{"192.0.2.0": true, "::ffff:192.0.2.255": true, "192.0.3.0": false, "2001:db8::ff": true, "2001:db8::fe": false, "invalid": false} {
		if got := IPAllowed(ranges, ip); got != want {
			t.Errorf("%s: %t want %t", ip, got, want)
		}
	}
	for _, bad := range [][]string{{"::ffff:192.0.2.5/80"}, {"192.0.2.1"}, make([]string, 129)} {
		if _, err := NormalizeCIDRs(bad); err == nil {
			t.Fatal("invalid range accepted")
		}
	}
	if !IPAllowed(nil, "unavailable") {
		t.Fatal("default policy changed")
	}
}
