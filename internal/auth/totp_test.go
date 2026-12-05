package auth

import (
	"testing"
	"time"
)

func TestTOTPMatchesRFC6238AndRejectsReusedSteps(t *testing.T) {
	key := []byte("12345678901234567890")
	for _, row := range []struct {
		unix int64
		code string
	}{{59, "287082"}, {1111111109, "081804"}, {1111111111, "050471"}, {1234567890, "005924"}, {2000000000, "279037"}, {20000000000, "353130"}} {
		now := time.Unix(row.unix, 0)
		for _, skew := range []time.Duration{-30 * time.Second, 0, 30 * time.Second} {
			step, ok := VerifyTOTP(key, row.code, now.Add(skew), -1)
			if !ok || step != row.unix/30 {
				t.Fatalf("time %d skew %s: %d %v", row.unix, skew, step, ok)
			}
			if _, ok := VerifyTOTP(key, row.code, now, step); ok {
				t.Fatal("accepted reused step")
			}
		}
		if _, ok := VerifyTOTP(key, row.code, now.Add(2*time.Minute), -1); ok {
			t.Fatal("accepted stale code")
		}
	}
}
