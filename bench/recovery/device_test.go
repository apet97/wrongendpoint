package recovery

import "testing"

func TestDeviceIOPreservesMeasuredZerosAndMissingCounters(t *testing.T) {
	got := parseDeviceIO("254:0 rbytes=0 wbytes=4096 rios=0 wios=1 dbytes=0\n8:1 wios=3 rios=2 rbytes=32 wbytes=64\n")
	if len(got) != 2 || got["254:0"] != (deviceIO{WriteBytes: 4096, Writes: 1}) ||
		got["8:1"] != (deviceIO{ReadBytes: 32, WriteBytes: 64, Reads: 2, Writes: 3}) {
		t.Fatalf("unexpected per-device counters: %+v", got)
	}
	for _, raw := range []string{
		"", "254:0 rbytes=0 wbytes=4096 rios=0\n",
		"254:0 rbytes=-1 wbytes=0 rios=0 wios=0\n",
		"unknown rbytes=0 wbytes=0 rios=0 wios=0\n",
	} {
		if got := parseDeviceIO(raw); len(got) != 0 {
			t.Fatalf("incomplete device measurement accepted: %+v", got)
		}
	}
}
