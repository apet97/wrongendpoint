package httpapi

import (
	"github.com/apet97/wrongendpoint/pkg/api"
	"testing"
)

func TestDiagnosisClassification(t *testing.T) {
	for _, x := range []struct {
		code                     int
		kind                     string
		paused, unverified, open bool
		want                     string
	}{{503, "http", false, false, false, "destination_down"}, {0, "dns", false, false, false, "destination_down"}, {504, "http", false, false, false, "timeout"}, {0, "timeout", false, false, false, "timeout"}, {403, "http", false, false, false, "auth_rejected"}, {422, "http", false, false, false, "payload_rejected"}, {429, "http", false, false, false, "rate_limited"}, {0, "blocked", false, false, false, "blocked_by_policy"}, {0, "transform", false, false, false, "transform_error"}, {503, "http", false, true, false, "unverified_destination"}, {503, "http", true, false, false, "paused"}, {503, "http", false, false, true, "circuit_open"}, {0, "lost", false, false, false, ""}} {
		var n *int
		if x.code != 0 {
			n = &x.code
		}
		a := []api.AttemptEvidence{{Status: "running"}, {Status: "failed", ResponseStatus: n, ErrorKind: x.kind}}
		if got := diagnose("pending", x.paused, !x.unverified, x.open, a); got != x.want {
			t.Errorf("%+v: %q", x, got)
		}
		if got := diagnose("succeeded", x.paused, !x.unverified, x.open, a); got != "" {
			t.Fatal("successful delivery misclassified")
		}
	}
}
