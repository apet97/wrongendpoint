package chat

import (
	"testing"

	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestHostedConnectorCatalogValidation(t *testing.T) {
	for _, tt := range []struct {
		driver           connectors.Driver
		origin, callback string
	}{
		{Slack(), "https://hooks.slack.com", "/services/T1/B2/fixture"},
		{Slack(), "https://hooks.slack-gov.com", "/services/T1/B2/fixture"},
		{Pumble(), "https://api.pumble.com", "/workspaces/w/incomingWebhooks/postMessage/fixture"},
		{Teams(), "https://prod-01.example.logic.azure.com", "/workflows/w/triggers/manual/paths/invoke?sig=fixture"},
		{Teams(), "https://example.environment.api.powerplatform.com", "/powerautomate/automations/direct/workflows/w/triggers/manual/paths/invoke?sig=fixture"},
		{Teams(), "https://example.webhook.office.com", "/webhookb2/w/IncomingWebhook/h"},
		{Discord(), "https://discord.com", "/api/webhooks/123/fixture"},
	} {
		t.Run(tt.origin, func(t *testing.T) {
			policy := &outbound.Policy{}
			callback := tt.origin + tt.callback
			binding := connectors.Binding{Target: tt.origin, Peer: "8.8.8.8", Resource: "channel", TargetDigest: connectors.Digest(callback)}
			credential := &api.DestinationAuth{Type: "bearer", Token: callback}
			if !tt.driver.ValidateBinding(binding, policy) || !tt.driver.CheckCredential(binding, credential, policy) {
				t.Fatal("hosted origin and sealed callback should be valid")
			}
			wrongPath := tt.origin + "/wrong"
			bad := binding
			bad.TargetDigest = connectors.Digest(wrongPath)
			if tt.driver.CheckCredential(bad, &api.DestinationAuth{Type: "bearer", Token: wrongPath}, policy) {
				t.Fatal("accepted a callback at the wrong path")
			}
			bad.Target = tt.origin + ".example"
			if tt.driver.ValidateBinding(bad, policy) {
				t.Fatal("accepted an unapproved hostname")
			}
			bad.Target = callback
			if tt.driver.ValidateBinding(bad, policy) {
				t.Fatal("accepted an unsealed callback URL")
			}
			bad = binding
			foreign := "https://unapproved.example" + tt.callback
			bad.TargetDigest = connectors.Digest(foreign)
			if tt.driver.CheckCredential(bad, &api.DestinationAuth{Type: "bearer", Token: foreign}, policy) ||
				tt.driver.CheckCredential(binding, &api.DestinationAuth{Type: "bearer", Token: callback + "x"}, policy) {
				t.Fatal("accepted a different origin or credential digest")
			}
		})
	}
}
