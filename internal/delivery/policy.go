// Package delivery implements the durable, at-least-once delivery engine.
package delivery

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

// DefaultRetryPolicy is applied to destinations that do not specify one.
// Schedule with defaults: 5 s, 10 s, 20 s, ... capped at 1 h, at most 8 attempts within 24 h.
func DefaultRetryPolicy() api.RetryPolicy {
	return api.RetryPolicy{
		MaxAttempts:      8,
		InitialBackoffMs: 5000,
		MaxBackoffMs:     3_600_000,
		Multiplier:       2,
		Jitter:           0.2,
		MaxAgeSeconds:    86_400,
		RetryOnStatus:    []string{"408", "425", "429", "5xx"},
		RetryOnNetwork:   true,
	}
}

// NormalizePolicy applies the given fields on top of base and validates the result.
// Pass DefaultRetryPolicy() as base for new destinations and the current policy for updates.
func NormalizePolicy(in *api.RetryPolicyInput, base api.RetryPolicy) (api.RetryPolicy, error) {
	out := base
	if in != nil {
		if in.MaxAttempts != 0 {
			out.MaxAttempts = in.MaxAttempts
		}
		if in.InitialBackoffMs != 0 {
			out.InitialBackoffMs = in.InitialBackoffMs
			if in.MaxBackoffMs == 0 && out.MaxBackoffMs < out.InitialBackoffMs {
				out.MaxBackoffMs = out.InitialBackoffMs
			}
		}
		if in.MaxBackoffMs != 0 {
			out.MaxBackoffMs = in.MaxBackoffMs
		}
		if in.Multiplier != 0 {
			out.Multiplier = in.Multiplier
		}
		if in.Jitter != nil {
			out.Jitter = *in.Jitter
		}
		if in.MaxAgeSeconds != 0 {
			out.MaxAgeSeconds = in.MaxAgeSeconds
		}
		if in.RetryOnStatus != nil {
			out.RetryOnStatus = in.RetryOnStatus
		}
		if in.RetryOnNetwork != nil {
			out.RetryOnNetwork = *in.RetryOnNetwork
		}
	}
	switch {
	case out.MaxAttempts < 1 || out.MaxAttempts > 50:
		return out, errors.New("retry_policy.max_attempts must be between 1 and 50")
	case out.InitialBackoffMs < 100 || out.InitialBackoffMs > 3_600_000:
		return out, errors.New("retry_policy.initial_backoff_ms must be between 100 and 3600000")
	case out.MaxBackoffMs < out.InitialBackoffMs || out.MaxBackoffMs > 86_400_000:
		return out, errors.New("retry_policy.max_backoff_ms must be between initial_backoff_ms and 86400000")
	case out.Multiplier < 1 || out.Multiplier > 10:
		return out, errors.New("retry_policy.multiplier must be between 1 and 10")
	case out.Jitter < 0 || out.Jitter > 1:
		return out, errors.New("retry_policy.jitter must be between 0 and 1")
	case out.MaxAgeSeconds < 1 || out.MaxAgeSeconds > 2_592_000:
		return out, errors.New("retry_policy.max_age_seconds must be between 1 and 2592000")
	}
	for _, s := range out.RetryOnStatus {
		if _, _, err := parseStatusPattern(s); err != nil {
			return out, err
		}
	}
	return out, nil
}

func parseStatusPattern(s string) (lo, hi int, err error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) == 3 && strings.HasSuffix(s, "xx") && s[0] >= '1' && s[0] <= '5' {
		lo = int(s[0]-'0') * 100
		return lo, lo + 99, nil
	}
	n, convErr := strconv.Atoi(s)
	if convErr != nil || n < 100 || n > 599 {
		return 0, 0, fmt.Errorf("retry_policy.retry_on_status: %q is not a status code (429) or class (5xx)", s)
	}
	return n, n, nil
}

// StatusMatches reports whether an HTTP status matches one of the patterns ("429", "5xx").
func StatusMatches(patterns []string, status int) bool {
	for _, p := range patterns {
		lo, hi, err := parseStatusPattern(p)
		if err == nil && status >= lo && status <= hi {
			return true
		}
	}
	return false
}

// Backoff returns the delay before the attempt that follows failed attempt number
// `attempt` (1-based). rnd must be uniform in [0, 1).
//
//	base  = min(max_backoff, initial_backoff * multiplier^(attempt-1))
//	delay = base * (1 - jitter + 2*jitter*rnd)        // base ± jitter, never above max_backoff
func Backoff(p api.RetryPolicy, attempt int, rnd float64) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	base := float64(p.InitialBackoffMs) * math.Pow(p.Multiplier, float64(attempt-1))
	maxMs := float64(p.MaxBackoffMs)
	if base > maxMs || math.IsInf(base, 0) || math.IsNaN(base) {
		base = maxMs
	}
	delay := base * (1 - p.Jitter + 2*p.Jitter*rnd)
	if delay > maxMs {
		delay = maxMs
	}
	if delay < 0 {
		delay = 0
	}
	return time.Duration(delay * float64(time.Millisecond))
}

// RetryAfter parses a Retry-After header (delta seconds or HTTP date).
func RetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(value); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second, true
	}
	for _, layout := range []string{time.RFC1123, time.RFC1123Z, time.RFC850, time.ANSIC} {
		if t, err := time.Parse(layout, value); err == nil {
			if d := t.Sub(now); d > 0 {
				return d, true
			}
			return 0, true
		}
	}
	return 0, false
}
