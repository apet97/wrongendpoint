package schema

import (
	"strings"
	"testing"
)

func TestProtectedComputationHeterogeneousInferenceLimits(t *testing.T) {
	for _, doc := range []string{"[0,true," + strings.Repeat("[", 32) + "0" + strings.Repeat("]", 32) + "]", "[0,true" + strings.Repeat(",0", 4094) + "]"} {
		if _, err := Infer([]byte(doc)); err == nil {
			t.Fatal("unconstrained items bypassed structural bounds")
		}
	}
	shape, err := Infer([]byte(`[0,true,{}]`))
	if err != nil || shape["items"] != nil {
		t.Fatal("bounded heterogeneous array lost its unconstrained schema")
	}
}
