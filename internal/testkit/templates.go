package testkit

import "github.com/apet97/wrongendpoint/pkg/api"

func h(pairs ...string) []api.Header {
	out := make([]api.Header, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, api.Header{Name: pairs[i], Value: pairs[i+1]})
	}
	return out
}

var Templates = []api.Template{
	{ID: "slack.event", Provider: "slack", Name: "Slack · event callback", Method: "POST", ContentType: "application/json", Headers: h("Content-Type", "application/json"), Body: `{"type":"event_callback","event":{"type":"message","text":"hello"}}`},
	{ID: "twilio.message", Provider: "twilio", Name: "Twilio · incoming message", Method: "POST", ContentType: "application/x-www-form-urlencoded", Headers: h("Content-Type", "application/x-www-form-urlencoded"), Body: `MessageSid=SM00000000000000000000000000000001&Body=Hello+world`},
	{ID: "paddle.transaction", Provider: "paddle", Name: "Paddle · transaction completed", Method: "POST", ContentType: "application/json", Headers: h("Content-Type", "application/json"), Body: `{"event_type":"transaction.completed","data":{"id":"txn_fixture"}}`},
	{ID: "square.payment", Provider: "square", Name: "Square · payment updated", Method: "POST", ContentType: "application/json", Headers: h("Content-Type", "application/json"), Body: `{"type":"payment.updated","data":{"type":"payment","id":"payment_fixture"}}`},
	{ID: "discord.interaction", Provider: "discord", Name: "Discord · interaction", Method: "POST", ContentType: "application/json", Headers: h("Content-Type", "application/json"), Body: `{"type":1,"application_id":"100000000000000001"}`},
	{ID: "sendgrid.delivered", Provider: "sendgrid", Name: "SendGrid · delivered", Method: "POST", ContentType: "application/json", Headers: h("Content-Type", "application/json"), Body: `[{"email":"recipient@example.invalid","event":"delivered","timestamp":1700000000}]`},
	{
		ID: "github.push", Provider: "github", Name: "GitHub · push", Method: "POST", ContentType: "application/json",
		Description: "A push of one commit to the default branch.",
		Headers:     h("Content-Type", "application/json", "User-Agent", "GitHub-Hookshot/synthetic", "X-GitHub-Event", "push", "X-GitHub-Delivery", "5d3c1f8e-6a2b-4c1d-9e7f-0a1b2c3d4e5f", "X-GitHub-Hook-ID", "400000001"),
		Body: `{
  "ref": "refs/heads/main",
  "before": "6113728f27ae82c7b1a177c8d03f9e96e0adf246",
  "after": "59b20b8d5c6ff8d09518454d4dd8b7b30f095ab5",
  "repository": {
    "id": 186853002,
    "name": "checkout-service",
    "full_name": "acme-example/checkout-service",
    "private": true,
    "default_branch": "main",
    "html_url": "https://github.com/acme-example/checkout-service"
  },
  "pusher": { "name": "octo-dev", "email": "octo-dev@example.com" },
  "sender": { "login": "octo-dev", "id": 21031067, "type": "User" },
  "created": false,
  "deleted": false,
  "forced": false,
  "compare": "https://github.com/acme-example/checkout-service/compare/6113728f27ae...59b20b8d5c6f",
  "commits": [
    {
      "id": "59b20b8d5c6ff8d09518454d4dd8b7b30f095ab5",
      "message": "Fix rounding in tax calculation",
      "timestamp": "2025-03-14T09:26:53Z",
      "author": { "name": "Octo Dev", "email": "octo-dev@example.com", "username": "octo-dev" },
      "added": [],
      "removed": [],
      "modified": ["internal/tax/round.go"]
    }
  ],
  "head_commit": {
    "id": "59b20b8d5c6ff8d09518454d4dd8b7b30f095ab5",
    "message": "Fix rounding in tax calculation",
    "timestamp": "2025-03-14T09:26:53Z"
  }
}`,
	},
	{
		ID: "github.pull_request.opened", Provider: "github", Name: "GitHub · pull_request opened", Method: "POST", ContentType: "application/json",
		Description: "A pull request was opened.",
		Headers:     h("Content-Type", "application/json", "User-Agent", "GitHub-Hookshot/synthetic", "X-GitHub-Event", "pull_request", "X-GitHub-Delivery", "0b7c2d1e-91a4-4f6b-8c3d-2e1f0a9b8c7d", "X-GitHub-Hook-ID", "400000001"),
		Body: `{
  "action": "opened",
  "number": 128,
  "pull_request": {
    "id": 1589420011,
    "number": 128,
    "state": "open",
    "title": "Add idempotency keys to refund API",
    "draft": false,
    "user": { "login": "octo-dev", "id": 21031067 },
    "head": { "ref": "feature/idempotent-refunds", "sha": "a3f5c1d2e4b6978801234567890abcdef1234567" },
    "base": { "ref": "main", "sha": "59b20b8d5c6ff8d09518454d4dd8b7b30f095ab5" },
    "additions": 214,
    "deletions": 37,
    "changed_files": 9,
    "html_url": "https://github.com/acme-example/checkout-service/pull/128"
  },
  "repository": { "id": 186853002, "full_name": "acme-example/checkout-service", "private": true },
  "sender": { "login": "octo-dev", "id": 21031067, "type": "User" }
}`,
	},
	{
		ID: "github.ping", Provider: "github", Name: "GitHub · ping", Method: "POST", ContentType: "application/json",
		Description: "Sent once when a webhook is created.",
		Headers:     h("Content-Type", "application/json", "User-Agent", "GitHub-Hookshot/synthetic", "X-GitHub-Event", "ping", "X-GitHub-Delivery", "f1e2d3c4-b5a6-4978-8a9b-0c1d2e3f4a5b", "X-GitHub-Hook-ID", "400000001"),
		Body: `{
  "zen": "Keep it logically awesome.",
  "hook_id": 400000001,
  "hook": { "type": "Repository", "id": 400000001, "active": true, "events": ["push", "pull_request"] },
  "repository": { "id": 186853002, "full_name": "acme-example/checkout-service" }
}`,
	},
	{
		ID: "stripe.payment_intent.succeeded", Provider: "stripe", Name: "Stripe · payment_intent.succeeded", Method: "POST", ContentType: "application/json",
		Description: "A payment was collected.",
		Headers:     h("Content-Type", "application/json; charset=utf-8", "User-Agent", "Stripe/1.0 (+https://stripe.com/docs/webhooks)"),
		Body: `{
  "id": "evt_3SyntheticPaymentOK0001",
  "object": "event",
  "api_version": "2025-03-31.basil",
  "created": 1741944413,
  "type": "payment_intent.succeeded",
  "livemode": false,
  "pending_webhooks": 1,
  "request": { "id": "req_synthetic0001", "idempotency_key": "8f1c2c6e-2b53-4c79-9a51-1c2d3e4f5a6b" },
  "data": {
    "object": {
      "id": "pi_3SyntheticIntent0001",
      "object": "payment_intent",
      "amount": 4250,
      "amount_received": 4250,
      "currency": "eur",
      "status": "succeeded",
      "customer": "cus_SyntheticCustomer01",
      "description": "Order #10482",
      "metadata": { "order_id": "10482" },
      "payment_method_types": ["card"],
      "receipt_email": "buyer@example.com"
    }
  }
}`,
	},
	{
		ID: "stripe.checkout.session.completed", Provider: "stripe", Name: "Stripe · checkout.session.completed", Method: "POST", ContentType: "application/json",
		Description: "A Checkout session finished successfully.",
		Headers:     h("Content-Type", "application/json; charset=utf-8", "User-Agent", "Stripe/1.0 (+https://stripe.com/docs/webhooks)"),
		Body: `{
  "id": "evt_1SyntheticCheckout0001",
  "object": "event",
  "api_version": "2025-03-31.basil",
  "created": 1741948012,
  "type": "checkout.session.completed",
  "livemode": false,
  "data": {
    "object": {
      "id": "cs_test_SyntheticSession0001",
      "object": "checkout.session",
      "amount_total": 12900,
      "currency": "usd",
      "mode": "subscription",
      "payment_status": "paid",
      "customer": "cus_SyntheticCustomer02",
      "customer_details": { "email": "jordan@example.com", "name": "Jordan Example" },
      "subscription": "sub_SyntheticSub0001",
      "metadata": { "plan": "team" }
    }
  }
}`,
	},
	{
		ID: "stripe.invoice.payment_failed", Provider: "stripe", Name: "Stripe · invoice.payment_failed", Method: "POST", ContentType: "application/json",
		Description: "A subscription renewal could not be charged.",
		Headers:     h("Content-Type", "application/json; charset=utf-8", "User-Agent", "Stripe/1.0 (+https://stripe.com/docs/webhooks)"),
		Body: `{
  "id": "evt_1SyntheticInvoiceFail01",
  "object": "event",
  "api_version": "2025-03-31.basil",
  "created": 1741951800,
  "type": "invoice.payment_failed",
  "livemode": false,
  "data": {
    "object": {
      "id": "in_SyntheticInvoice0001",
      "object": "invoice",
      "amount_due": 4900,
      "attempt_count": 2,
      "currency": "usd",
      "customer": "cus_SyntheticCustomer03",
      "status": "open",
      "subscription": "sub_SyntheticSub0002",
      "next_payment_attempt": 1742211000
    }
  }
}`,
	},
	{
		ID: "shopify.orders.create", Provider: "shopify", Name: "Shopify · orders/create", Method: "POST", ContentType: "application/json",
		Description: "A new order was placed.",
		Headers: h("Content-Type", "application/json", "User-Agent", "Shopify-Captain-Hook", "X-Shopify-Topic", "orders/create", "X-Shopify-Shop-Domain", "acme-example.myshopify.com",
			"X-Shopify-API-Version", "2025-01", "X-Shopify-Webhook-Id", "b54557e4-bdd9-4b37-8a5f-bf7d70bcd043", "X-Shopify-Triggered-At", "2025-03-14T10:12:44.123456789Z"),
		Body: `{
  "id": 820982911946154508,
  "admin_graphql_api_id": "gid://shopify/Order/820982911946154508",
  "name": "#1042",
  "email": "sam@example.com",
  "created_at": "2025-03-14T10:12:44Z",
  "currency": "USD",
  "total_price": "148.00",
  "subtotal_price": "138.00",
  "total_tax": "10.00",
  "financial_status": "paid",
  "fulfillment_status": null,
  "customer": { "id": 115310627314723954, "email": "sam@example.com", "first_name": "Sam", "last_name": "Example" },
  "line_items": [
    { "id": 866550311766439020, "title": "Trail Running Shoe", "quantity": 1, "price": "118.00", "sku": "TRS-42-BLK" },
    { "id": 141249953214522974, "title": "Merino Socks", "quantity": 2, "price": "10.00", "sku": "MS-M-GRY" }
  ],
  "shipping_address": { "city": "Portland", "province_code": "OR", "country_code": "US", "zip": "97201" }
}`,
	},
	{
		ID: "shopify.customers.create", Provider: "shopify", Name: "Shopify · customers/create", Method: "POST", ContentType: "application/json",
		Description: "A customer account was created.",
		Headers: h("Content-Type", "application/json", "User-Agent", "Shopify-Captain-Hook", "X-Shopify-Topic", "customers/create", "X-Shopify-Shop-Domain", "acme-example.myshopify.com",
			"X-Shopify-API-Version", "2025-01", "X-Shopify-Webhook-Id", "0c7c6a7e-9a11-4f0e-b0a5-5b6c7d8e9f01"),
		Body: `{
  "id": 706405506930370084,
  "email": "riley@example.com",
  "created_at": "2025-03-14T11:02:10Z",
  "first_name": "Riley",
  "last_name": "Example",
  "orders_count": 0,
  "state": "enabled",
  "verified_email": true,
  "tags": "newsletter",
  "currency": "USD"
}`,
	},
	{
		ID: "standard_webhooks.user.created", Provider: "standard_webhooks", Name: "Standard Webhooks · user.created", Method: "POST", ContentType: "application/json",
		Description: "An event in the Standard Webhooks payload convention (type, timestamp, data).",
		Headers:     h("Content-Type", "application/json", "User-Agent", "Svix-Webhooks/synthetic"),
		Body: `{
  "type": "user.created",
  "timestamp": "2025-03-14T12:00:00.000000Z",
  "data": {
    "id": "user_2b7Qm9Jd4sT1",
    "email": "alex@example.com",
    "first_name": "Alex",
    "last_name": "Example",
    "created_at": "2025-03-14T11:59:58Z"
  }
}`,
	},
	{
		ID: "generic.order.created", Provider: "generic", Name: "Generic · JSON event", Method: "POST", ContentType: "application/json",
		Description: "A plain JSON event for custom integrations.",
		Headers:     h("Content-Type", "application/json", "User-Agent", "acme-events/1.4"),
		Body: `{
  "event": "order.created",
  "id": "ord_10482",
  "occurred_at": "2025-03-14T09:30:00Z",
  "data": { "total": 4250, "currency": "EUR", "items": 3, "customer_id": "cus_8841" }
}`,
	},
	{
		ID: "generic.form", Provider: "generic", Name: "Generic · form-encoded", Method: "POST", ContentType: "application/x-www-form-urlencoded",
		Description: "A URL-encoded form body, as sent by older integrations.",
		Headers:     h("Content-Type", "application/x-www-form-urlencoded", "User-Agent", "legacy-notifier/2.1"),
		Body:        `event=subscription.renewed&account_id=4821&plan=team&amount=49.00&currency=USD`,
	},
	{
		ID: "generic.xml", Provider: "generic", Name: "Generic · XML", Method: "POST", ContentType: "application/xml",
		Description: "An XML notification.",
		Headers:     h("Content-Type", "application/xml", "User-Agent", "erp-connector/7.0"),
		Body: `<?xml version="1.0" encoding="UTF-8"?>
<notification type="shipment.dispatched">
  <shipment id="SHP-20931">
    <carrier>ACME Freight</carrier>
    <tracking>1Z999AA10123456784</tracking>
    <dispatchedAt>2025-03-14T08:15:00Z</dispatchedAt>
  </shipment>
</notification>`,
	},
}

func TemplateByID(id string) (api.Template, bool) {
	for _, t := range Templates {
		if t.ID == id {
			return t, true
		}
	}
	return api.Template{}, false
}
