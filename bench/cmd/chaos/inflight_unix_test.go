//go:build unix

package main

import (
	"testing"
	"time"
)

func TestFlightMeterMeasuresEachArrivalUntilCompletionOrExactTimeout(t *testing.T) {
	m := newFlightMeter(2, time.Second)
	t0 := time.Unix(1, 0)
	first := m.enter(t0)
	second := m.enter(t0)
	first()
	third := m.enter(t0.Add(time.Millisecond))
	fourth := m.enter(t0.Add(2 * time.Millisecond))
	if got := m.snapshot(); got != (concurrencySample{2, 3, 4, 1}) {
		t.Fatalf("overlap: %+v", got)
	}
	fourth()
	fifth := m.enter(t0.Add(time.Second))
	second()
	third()
	fifth()
	if got := m.snapshot(); got != (concurrencySample{2, 3, 5, 1}) {
		t.Fatalf("expiry must free only its own slot: %+v", got)
	}
}
