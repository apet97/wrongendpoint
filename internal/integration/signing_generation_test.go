package integration

import (
	"testing"

	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestSigningKeyGenerationAcrossRotation(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	ep, ingest := f.endpoint(map[string]any{
		"verification": map[string]string{"provider": "github"}, "reject_invalid": true,
	})
	path := "/endpoints/" + ep + "/secrets"
	first := f.c.Post(path, map[string]any{"secret": "first-fixture-signing-key"}).Want(201)
	second := f.c.Post(path, map[string]any{"secret": "second-fixture-signing-key", "use_class": "verification_only", "expire_others_in_hours": 1}).Want(201)
	if first.Map()["generation"].(float64) >= second.Map()["generation"].(float64) {
		t.Fatal("rotation did not allocate a new generation")
	}
	other, _ := f.endpoint(nil)
	f.c.Delete("/endpoints/" + other + "/secrets/" + first.Str("id")).Want(404)
	const body = "fixture body"
	capture := func(secret string) (int, string) {
		headers, err := signature.Sign(signature.Policy{Provider: signature.GitHub}, secret, signature.SignInput{Body: []byte(body)})
		if err != nil {
			t.Fatal(err)
		}
		return send(t, ingest, body, headers)
	}
	status, event := capture("first-fixture-signing-key")
	if status != 200 || event == "" {
		t.Fatalf("overlapping key rejected with status %d", status)
	}
	ev := f.c.Get("/events/" + event).Want(200).Map()
	result := ev["verification"].(map[string]any)
	if result["matched_secret_id"] != first.Str("id") || result["matched_secret_generation"] != first.Map()["generation"] ||
		result["matched_secret_expires_at"] == nil {
		t.Fatalf("wrong capture verification metadata: %v", result)
	}
	sqlExec(f, `UPDATE endpoint_secrets SET expires_at=now()-interval '1 second' WHERE id=$1`, first.Str("id"))
	if status, _ := capture("first-fixture-signing-key"); status == 200 {
		t.Fatal("admission accepted the expired generation")
	}
	if status, _ := capture("second-fixture-signing-key"); status != 200 {
		t.Fatalf("admission rejected the replacement generation with status %d", status)
	}
	f.c.Post("/endpoints/"+ep+"/send", map[string]any{
		"body": body, "signing": map[string]any{"use_endpoint_policy": true},
	}).Want(422)
}
