package delivery

import (
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/wrongendpoint/wrongendpoint/internal/outbound"
	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

func TestNormalizePolicy(t *testing.T) {
	p, err := NormalizePolicy(nil, DefaultRetryPolicy())
	if err != nil || p.MaxAttempts != 8 || !p.RetryOnNetwork {
		t.Fatalf("defaults: %+v %v", p, err)
	}
	zero, off := 0.0, false
	p, err = NormalizePolicy(&api.RetryPolicyInput{MaxAttempts: 3, Jitter: &zero, RetryOnNetwork: &off}, DefaultRetryPolicy())
	if err != nil || p.MaxAttempts != 3 || p.InitialBackoffMs != 5000 || p.Jitter != 0 || p.RetryOnNetwork {
		t.Fatalf("partial: %+v %v", p, err)
	}
	// An update keeps the fields that are not mentioned.
	p2, err := NormalizePolicy(&api.RetryPolicyInput{MaxAgeSeconds: 60}, p)
	if err != nil || p2.MaxAttempts != 3 || p2.MaxAgeSeconds != 60 || p2.RetryOnNetwork {
		t.Fatalf("update: %+v %v", p2, err)
	}
	// A large initial backoff raises the cap instead of producing an inconsistent policy.
	if p3, err := NormalizePolicy(&api.RetryPolicyInput{InitialBackoffMs: 100, MaxBackoffMs: 400}, DefaultRetryPolicy()); err != nil || p3.MaxBackoffMs != 400 {
		t.Fatalf("explicit cap: %+v %v", p3, err)
	}
	bad := 1.5
	for _, in := range []api.RetryPolicyInput{
		{MaxAttempts: 51}, {InitialBackoffMs: 50}, {InitialBackoffMs: 5000, MaxBackoffMs: 1000}, {Multiplier: 0.5}, {Jitter: &bad},
		{MaxAgeSeconds: 99999999}, {RetryOnStatus: []string{"6xx"}}, {RetryOnStatus: []string{"abc"}}, {RetryOnStatus: []string{"99"}},
	} {
		if _, err := NormalizePolicy(&in, DefaultRetryPolicy()); err == nil {
			t.Errorf("policy must be rejected: %+v", in)
		}
	}
}

func TestStatusMatches(t *testing.T) {
	pats := []string{"408", "429", "5xx"}
	for status, want := range map[int]bool{500: true, 503: true, 599: true, 429: true, 408: true, 400: false, 404: false, 301: false, 200: false} {
		if StatusMatches(pats, status) != want {
			t.Errorf("status %d: want %v", status, want)
		}
	}
}

// Property: backoff is non-negative, never above max_backoff, and within the jitter band
// around the exponential base.
func TestBackoffBounds(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		p := api.RetryPolicy{
			InitialBackoffMs: rapid.IntRange(100, 60_000).Draw(t, "initial"),
			Multiplier:       rapid.Float64Range(1, 10).Draw(t, "mult"),
			Jitter:           rapid.Float64Range(0, 1).Draw(t, "jitter"),
		}
		p.MaxBackoffMs = rapid.IntRange(p.InitialBackoffMs, 86_400_000).Draw(t, "max")
		attempt := rapid.IntRange(1, 60).Draw(t, "attempt")
		rnd := rapid.Float64Range(0, 0.999999).Draw(t, "rnd")
		d := Backoff(p, attempt, rnd)
		maxD := time.Duration(p.MaxBackoffMs) * time.Millisecond
		if d < 0 || d > maxD {
			t.Fatalf("backoff %s outside [0, %s]", d, maxD)
		}
		lowest := time.Duration(float64(p.InitialBackoffMs)*(1-p.Jitter)) * time.Millisecond
		if attempt == 1 && d < lowest-time.Millisecond {
			t.Fatalf("first backoff %s below the jitter band (%s)", d, lowest)
		}
	})
	// Without jitter the schedule is exactly exponential and capped.
	p := api.RetryPolicy{InitialBackoffMs: 1000, MaxBackoffMs: 8000, Multiplier: 2}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second}
	for i, w := range want {
		if got := Backoff(p, i+1, 0.5); got != w {
			t.Errorf("attempt %d: got %s want %s", i+1, got, w)
		}
	}
}

func TestDecide(t *testing.T) {
	p := DefaultRetryPolicy()
	p.Jitter = 0
	now := time.Unix(1_700_000_000, 0)
	deadline := now.Add(time.Hour)
	type tc struct {
		name       string
		attempt    int
		max        int
		status     int
		kind       string
		retryAfter time.Duration
		want       string
		wantDelay  time.Duration
	}
	cases := []tc{
		{"2xx succeeds", 1, 8, 204, "", 0, "succeeded", 0},
		{"500 retries with backoff", 1, 8, 500, "", 0, "pending", 5 * time.Second},
		{"third failure backs off further", 3, 8, 502, "", 0, "pending", 20 * time.Second},
		{"429 honors Retry-After when longer", 1, 8, 429, "", 90 * time.Second, "pending", 90 * time.Second},
		{"Retry-After shorter than backoff is ignored", 3, 8, 503, "", time.Second, "pending", 20 * time.Second},
		{"Retry-After is capped at max_backoff", 1, 8, 503, "", 48 * time.Hour, "pending", time.Hour},
		{"404 is permanent", 1, 8, 404, "", 0, "dead", 0},
		{"508 loop detected is never retried", 1, 8, 508, "", 0, "dead", 0},
		{"301 is permanent (redirects are not followed)", 1, 8, 301, "", 0, "dead", 0},
		{"timeout retries", 1, 8, 0, outbound.KindTimeout, 0, "pending", 5 * time.Second},
		{"dns failure retries", 2, 8, 0, outbound.KindDNS, 0, "pending", 10 * time.Second},
		{"policy block is permanent", 1, 8, 0, outbound.KindBlocked, 0, "dead", 0},
		{"transform error is permanent", 1, 8, 0, "transform", 0, "dead", 0},
		{"attempts exhausted", 8, 8, 500, "", 0, "dead", 0},
		{"shutdown interruption retries immediately", 1, 8, 0, outbound.KindCanceled, 0, "pending", 0},
	}
	for _, c := range cases {
		d := Decide(p, c.attempt, c.max, deadline, now, c.status, c.kind, c.retryAfter, 0.5)
		if d.NextStatus != c.want {
			t.Errorf("%s: got %s, want %s (%s)", c.name, d.NextStatus, c.want, d.Reason)
			continue
		}
		if c.want == "pending" && d.NextAt.Sub(now) != c.wantDelay {
			t.Errorf("%s: delay %s, want %s", c.name, d.NextAt.Sub(now), c.wantDelay)
		}
	}
	// Max age: a retry that would land after the deadline dead-letters instead.
	if d := Decide(p, 1, 8, now.Add(3*time.Second), now, 500, "", 0, 0.5); d.NextStatus != "dead" {
		t.Errorf("retry after deadline must dead-letter, got %+v", d)
	}
	noNet := p
	noNet.RetryOnNetwork = false
	if d := Decide(noNet, 1, 8, deadline, now, 0, outbound.KindConnect, 0, 0.5); d.NextStatus != "dead" {
		t.Errorf("network retries disabled: got %+v", d)
	}
}

// Property: Decide never schedules a retry beyond the attempt limit or the deadline, and
// a pending decision is always in the future relative to now.
func TestDecideInvariants(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		p := DefaultRetryPolicy()
		p.Jitter = rapid.Float64Range(0, 1).Draw(t, "jitter")
		maxAttempts := rapid.IntRange(1, 50).Draw(t, "max")
		attempt := rapid.IntRange(1, 60).Draw(t, "attempt")
		now := time.Unix(1_700_000_000, 0)
		deadline := now.Add(time.Duration(rapid.Int64Range(-3600, 86_400).Draw(t, "deadline")) * time.Second)
		status := rapid.SampledFrom([]int{0, 200, 201, 301, 400, 404, 408, 429, 500, 503}).Draw(t, "status")
		kind := ""
		if status == 0 {
			kind = rapid.SampledFrom([]string{outbound.KindTimeout, outbound.KindDNS, outbound.KindBlocked, outbound.KindConnect, "transform"}).Draw(t, "kind")
		}
		retryAfter := time.Duration(rapid.Int64Range(0, 7200).Draw(t, "retryAfter")) * time.Second
		d := Decide(p, attempt, maxAttempts, deadline, now, status, kind, retryAfter, rapid.Float64Range(0, 0.999).Draw(t, "rnd"))
		switch d.NextStatus {
		case "succeeded":
			if status < 200 || status > 299 {
				t.Fatalf("succeeded with status %d", status)
			}
		case "pending":
			if attempt >= maxAttempts {
				t.Fatalf("retry scheduled after the last attempt (%d of %d)", attempt, maxAttempts)
			}
			if d.NextAt.After(deadline) || d.NextAt.Before(now) {
				t.Fatalf("retry at %s outside [now, deadline %s]", d.NextAt, deadline)
			}
		case "dead":
		default:
			t.Fatalf("unknown status %q", d.NextStatus)
		}
	})
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	if d, ok := RetryAfter("120", now); !ok || d != 2*time.Minute {
		t.Errorf("seconds: %v %v", d, ok)
	}
	if d, ok := RetryAfter("Wed, 01 Jan 2025 00:00:30 GMT", now); !ok || d != 30*time.Second {
		t.Errorf("date: %v %v", d, ok)
	}
	for _, bad := range []string{"", "soon", "-5"} {
		if _, ok := RetryAfter(bad, now); ok {
			t.Errorf("%q must not parse", bad)
		}
	}
}
