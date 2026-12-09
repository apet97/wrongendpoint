package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

type CustomerPath struct {
	IDIn
	CustomerID string `path:"customer_id" format:"uuid"`
}

type SubscriptionPath struct {
	IDIn
	SubscriptionID string `path:"subscription_id" format:"uuid"`
}

type NamedInput struct {
	Name string `json:"name" minLength:"1" maxLength:"100"`
}

var safeTopic = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,79}$`)

func executionActor(p *auth.Principal) store.ExecutionActor {
	return store.ExecutionActor{Kind: string(p.Kind), ID: p.ActorID(), Session: p.SessionID}
}

func capability(in, scheme, prefix string) (string, error) {
	token, ok := strings.CutPrefix(in, scheme+" ")
	if !ok || !strings.HasPrefix(token, prefix) || len(token) != len(prefix)+52 || strings.ContainsAny(token, " \t,\r\n") {
		return "", newError(http.StatusUnauthorized, "invalid_capability", "Supply a current capability for this operation.")
	}
	return token, nil
}

func featureMutation(p *auth.Principal) error {
	if p.IsDemo || p.ApprovalRequired {
		return errForbidden("This operation requires a workspace user or a directly authorized workspace token.")
	}
	return nil
}

func (s *Server) featureError(err error, resource string) error {
	switch {
	case errors.Is(err, store.ErrFeatureBudget), errors.Is(err, store.ErrTransmissionBudget):
		return newError(http.StatusTooManyRequests, "execution_capacity", "The workspace has exhausted the capacity for this operation.")
	case errors.Is(err, store.ErrTunnelSessionActive):
		return errConflict("tunnel_session_active", "Use explicit takeover to replace the active session.")
	case errors.Is(err, store.ErrTunnelExpired):
		return newError(http.StatusUnauthorized, "tunnel_lease_expired", "Reconnect the expired generation.")
	case errors.Is(err, store.ErrTunnelLease):
		return newError(http.StatusUnauthorized, "stale_tunnel_lease", "The session was replaced or revoked. Start a new agent explicitly to take over.")
	case errors.Is(err, store.ErrTunnelDispatchActive), errors.Is(err, store.ErrPublisherWriteActive):
		return errConflict("transmission_active", "Wait for the in-flight transmission window to close.")
	case errors.Is(err, store.ErrExecutionApproval):
		return errForbidden("The initiating authority is no longer valid.")
	default:
		return s.mapStoreErr(err, resource)
	}
}

type publisherPageIn struct {
	IDIn
	PageIn
}
type publisherTopicPageIn struct {
	IDIn
	Cursor string `query:"cursor" maxLength:"80" doc:"Topic returned as next_cursor by the previous page."`
	Limit  int    `query:"limit" minimum:"1" maximum:"200" default:"50"`
}

func (s *Server) registerPublishing() {
	const tag = "Publishing"
	const app = "/publishers/{id}"
	const customer = app + "/customers/{customer_id}"
	const subscription = app + "/subscriptions/{subscription_id}"
	read := perm(api.RoleViewer, "publishing:read")
	admin := perm(api.RoleAdmin, "publishing:admin")
	send := perm(api.RoleMember, "publishing:send")

	reg(s, http.MethodGet, "/publishers", "list-publishers", tag, "List publishing applications", read,
		func(ctx context.Context, in *PageIn) (*Out[api.Page[api.Publisher]], error) {
			rows, err := s.store.Publishers(ctx, mustPrincipal(ctx).WorkspaceID, in.params())
			return out(rows), s.featureError(err, "publishers")
		})
	type createIn struct{ Body NamedInput }
	regAtomic(s, http.MethodPost, "/publishers", "create-publisher", tag, "Create a publishing application", admin,
		func(ctx context.Context, in *createIn) (*Out[api.Publisher], error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			name := strings.TrimSpace(in.Body.Name)
			if name == "" {
				return nil, errInvalid("name", "Enter an application name.")
			}
			row, err := s.store.CreatePublisher(ctx, p.WorkspaceID, name)
			if err != nil {
				return nil, s.featureError(err, "publisher")
			}
			return out(*row), s.audit(ctx, "publisher.create", "publisher", row.ID, nil)
		}, status(http.StatusCreated))

	reg(s, http.MethodGet, app+"/topics", "list-publisher-topics", tag, "List catalog topics", read,
		func(ctx context.Context, in *publisherTopicPageIn) (*Out[api.Page[string]], error) {
			rows, err := s.store.PublisherTopics(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, store.PageParams{Cursor: in.Cursor, Limit: in.Limit})
			return out(rows), s.featureError(err, "publisher")
		})
	type topicIn struct {
		IDIn
		Body struct {
			Topic string `json:"topic" minLength:"1" maxLength:"80"`
		}
	}
	regAtomic(s, http.MethodPost, app+"/topics", "add-publisher-topic", tag, "Add a catalog topic", admin,
		func(ctx context.Context, in *topicIn) (*struct{}, error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			if !safeTopic.MatchString(in.Body.Topic) {
				return nil, errInvalid("topic", "Use a lowercase topic with letters, digits, dots, underscores or hyphens.")
			}
			if err := s.store.AddPublisherTopic(ctx, p.WorkspaceID, in.ID, in.Body.Topic); err != nil {
				return nil, s.featureError(err, "publisher")
			}
			return nil, s.audit(ctx, "publisher.topic_add", "publisher", in.ID, map[string]any{"topic": in.Body.Topic})
		}, status(http.StatusNoContent))

	reg(s, http.MethodGet, app+"/customers", "list-publisher-customers", tag, "List publishing customers", read,
		func(ctx context.Context, in *publisherPageIn) (*Out[api.Page[api.PublisherCustomer]], error) {
			rows, err := s.store.PublisherCustomers(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.params())
			return out(rows), s.featureError(err, "publisher")
		})
	type createCustomerIn struct {
		IDIn
		Body NamedInput
	}
	regAtomic(s, http.MethodPost, app+"/customers", "create-publisher-customer", tag, "Create a publishing customer", admin,
		func(ctx context.Context, in *createCustomerIn) (*Out[api.PublisherCustomer], error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			name := strings.TrimSpace(in.Body.Name)
			if name == "" {
				return nil, errInvalid("name", "Enter a customer name.")
			}
			row, err := s.store.CreatePublisherCustomer(ctx, p.WorkspaceID, in.ID, name)
			if err != nil {
				return nil, s.featureError(err, "publisher")
			}
			return out(*row), s.audit(ctx, "publisher.customer_create", "publisher_customer", row.ID, nil)
		}, status(http.StatusCreated))

	reg(s, http.MethodGet, customer, "get-publisher-customer", tag, "Read customer subscriptions and delivery analytics", read,
		func(ctx context.Context, in *struct {
			CustomerPath
			PageIn
		}) (*Out[api.SubscriberAnalytics], error) {
			row, err := s.store.SubscriberAnalytics(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.CustomerID, false, in.params())
			if err != nil {
				return nil, s.featureError(err, "customer")
			}
			return out(*row), nil
		})
	regAtomic(s, http.MethodPost, customer+"/portal", "issue-subscriber-portal", tag, "Issue or replace a customer portal credential", admin,
		func(ctx context.Context, in *CustomerPath) (*Out[api.CapabilityIssue], error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			issue, err := s.store.IssueSubscriberPortal(ctx, p.WorkspaceID, in.ID, in.CustomerID)
			if err != nil {
				return nil, s.featureError(err, "customer")
			}
			return out(issue), s.audit(ctx, "publisher.portal_issue", "publisher_customer", in.CustomerID, nil)
		})
	regAtomic(s, http.MethodDelete, customer+"/portal", "revoke-subscriber-portal", tag, "Revoke a customer portal credential", admin,
		func(ctx context.Context, in *CustomerPath) (*struct{}, error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			if err := s.store.RevokeSubscriberPortal(ctx, p.WorkspaceID, in.ID, in.CustomerID); err != nil {
				return nil, s.featureError(err, "customer")
			}
			return nil, s.audit(ctx, "publisher.portal_revoke", "publisher_customer", in.CustomerID, nil)
		}, status(http.StatusNoContent))

	type subscribeIn struct {
		CustomerPath
		Body struct {
			DestinationID string `json:"destination_id" format:"uuid"`
			Topic         string `json:"topic" minLength:"1" maxLength:"80"`
			Deduplicates  bool   `json:"deduplicates" doc:"The customer deduplicates repeated requests using webhook-id."`
		}
	}
	regAtomic(s, http.MethodPost, customer+"/subscriptions", "create-publisher-subscription", tag, "Bind a verified destination and issue its signing key", admin,
		func(ctx context.Context, in *subscribeIn) (*Out[api.SubscriptionIssue], error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			if !p.HasScope("destinations:read") {
				return nil, errForbidden("Binding a subscription requires destination access.")
			}
			d, err := s.store.GetDestination(ctx, p.WorkspaceID, in.Body.DestinationID, true)
			if err != nil {
				return nil, s.featureError(err, "destination")
			}
			u, err := url.Parse(d.URL)
			if err != nil || config.MatchesAuthority(s.cfg.BaseURL, u.Host) || config.MatchesAuthority(s.cfg.IngestBaseURL, u.Host) ||
				u.RawQuery != "" || u.ForceQuery || !d.Verified || (d.VerificationMethod != "challenge" && d.VerificationMethod != "well_known") {
				return nil, errInvalid("destination_id", "Choose an externally verified subscription URL without a query string.")
			}
			if _, err = s.outbound.Policy().CheckURL(d.URL); err != nil {
				return nil, s.featureError(err, "destination")
			}
			row, err := s.store.CreatePublisherSubscription(ctx, p.WorkspaceID, in.ID, in.CustomerID, d.ID, in.Body.Topic, d.DispatchVersion, in.Body.Deduplicates)
			if err != nil {
				return nil, s.featureError(err, "subscription binding")
			}
			return out(*row), s.audit(ctx, "publisher.subscription_create", "publisher_subscription", row.Subscription.ID, map[string]any{"key_id": row.Key.ID})
		}, status(http.StatusCreated))

	regAtomic(s, http.MethodDelete, subscription, "revoke-publisher-subscription", tag, "Revoke a subscription and retire its signing keys", admin,
		func(ctx context.Context, in *SubscriptionPath) (*struct{}, error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			if err := s.store.RevokePublisherSubscription(ctx, p.WorkspaceID, in.ID, in.SubscriptionID); err != nil {
				return nil, s.featureError(err, "subscription")
			}
			return nil, s.audit(ctx, "publisher.subscription_revoke", "publisher_subscription", in.SubscriptionID, nil)
		}, status(http.StatusNoContent))

	reg(s, http.MethodGet, subscription+"/keys", "list-publisher-keys", tag, "List active signing key metadata", admin,
		func(ctx context.Context, in *SubscriptionPath) (*Out[[]api.PublisherKey], error) {
			rows, err := s.store.PublisherKeys(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.SubscriptionID)
			return out(rows), s.featureError(err, "publisher keys")
		})
	type rotateIn struct {
		SubscriptionPath
		Body struct {
			Overlap int `json:"overlap_seconds" minimum:"0" maximum:"86400"`
		}
	}
	regAtomic(s, http.MethodPost, subscription+"/keys", "rotate-publisher-key", tag, "Rotate a subscriber signing key", admin,
		func(ctx context.Context, in *rotateIn) (*Out[api.SigningKeyIssue], error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			row, err := s.store.RotatePublisherKey(ctx, p.WorkspaceID, in.ID, in.SubscriptionID, in.Body.Overlap)
			if err != nil {
				return nil, s.featureError(err, "signing key")
			}
			return out(row), s.audit(ctx, "publisher.key_rotate", "publisher_subscription", in.SubscriptionID, map[string]any{"key_id": row.ID})
		}, status(http.StatusCreated))
	type retireIn struct {
		SubscriptionPath
		KeyID string `path:"key_id" format:"uuid"`
	}
	regAtomic(s, http.MethodDelete, subscription+"/keys/{key_id}", "retire-publisher-key", tag, "Retire an overlap signing key", admin,
		func(ctx context.Context, in *retireIn) (*struct{}, error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			if err := s.store.RetirePublisherKey(ctx, p.WorkspaceID, in.ID, in.SubscriptionID, in.KeyID); err != nil {
				return nil, s.featureError(err, "overlap signing key")
			}
			return nil, s.audit(ctx, "publisher.key_retire", "publisher_subscription", in.SubscriptionID, map[string]any{"key_id": in.KeyID})
		}, status(http.StatusNoContent))

	reg(s, http.MethodGet, app+"/publications", "list-publications", tag, "List recent publication receipts", read,
		func(ctx context.Context, in *publisherPageIn) (*Out[api.Page[api.Publication]], error) {
			rows, err := s.store.Publications(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.params())
			return out(rows), s.featureError(err, "publisher")
		})
	type publishIn struct {
		IDIn
		Key  string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"200"`
		Body struct {
			Topic   string `json:"topic" minLength:"1" maxLength:"80"`
			Payload string `json:"payload" maxLength:"65536" doc:"JSON text embedded verbatim as data in the outgoing message."`
		}
	}
	regAtomic(s, http.MethodPost, app+"/publications", "publish-webhook", tag, "Publish a catalog event", send,
		func(ctx context.Context, in *publishIn) (*Out[api.Publication], error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			if !safeTopic.MatchString(in.Body.Topic) {
				return nil, errInvalid("topic", "Choose a registered topic.")
			}
			if s.cfg.DataCredentials().ContainsOutputCredential(in.Body.Payload) {
				return nil, errInvalid("payload", "Remove installation credentials before publishing.")
			}
			if len(in.Body.Payload) > 65536 || !json.Valid([]byte(in.Body.Payload)) {
				return nil, errInvalid("payload", "Enter at most 64 KiB of valid JSON.")
			}
			row, fresh, err := s.store.Publish(ctx, p.WorkspaceID, in.ID, executionActor(p), in.Key, in.Body.Topic, in.Body.Payload)
			if err != nil {
				return nil, s.featureError(err, "publication topic")
			}
			if fresh {
				if err := s.audit(ctx, "publisher.publish", "publication", row.ID, map[string]any{"deliveries": row.DeliveryCount}); err != nil {
					return nil, err
				}
			}
			return out(*row), nil
		}, status(http.StatusCreated))

	type subscriberRetryIn struct {
		CustomerPath
		DeliveryID string `path:"delivery_id" format:"uuid"`
	}
	regAtomic(s, http.MethodPost, customer+"/deliveries/{delivery_id}/retry", "retry-publisher-delivery", tag, "Retry a settled delivery with a customer deduplication contract", admin,
		func(ctx context.Context, in *subscriberRetryIn) (*struct{}, error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			if err := s.store.RetryPublisherDelivery(ctx, p.WorkspaceID, in.ID, in.CustomerID, in.DeliveryID); err != nil {
				return nil, s.featureError(err, "retryable delivery")
			}
			return nil, s.audit(ctx, "publisher.delivery_retry", "publisher_delivery", in.DeliveryID, nil)
		}, status(http.StatusNoContent))
	regAtomic(s, http.MethodPost, customer+"/deliveries/{delivery_id}/abandon", "abandon-publisher-hold", tag, "Close a held publication delivery with unknown outcome", admin,
		func(ctx context.Context, in *subscriberRetryIn) (*struct{}, error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			if !p.HasScope("effects:reconcile") {
				return nil, errForbidden("Closing a held effect requires effects:reconcile.")
			}
			attempt, err := s.store.AbandonPublisherHold(ctx, p.WorkspaceID, in.ID, in.CustomerID, in.DeliveryID)
			if err != nil {
				return nil, s.featureError(err, "held publication delivery")
			}
			return nil, s.audit(ctx, "publisher.hold_abandon", "publisher_delivery", in.DeliveryID, map[string]any{"attempt_id": attempt, "outcome": "unknown"})
		}, status(http.StatusNoContent))

	s.registerSubscriberPortal()
}

type SubscriberHeader struct {
	Authorization string `header:"Authorization" doc:"Subscriber followed by the issued portal credential."`
}

func (s *Server) subscriber(ctx context.Context, h SubscriberHeader) (*store.SubscriberAuthority, error) {
	token, err := capability(h.Authorization, "Subscriber", "we_portal_")
	if err != nil {
		return nil, err
	}
	a, err := s.store.SubscriberPortal(ctx, token)
	if errors.Is(err, store.ErrNotFound) {
		return nil, newError(http.StatusUnauthorized, "invalid_capability", "Supply a current customer portal credential.")
	}
	return a, s.featureError(err, "subscriber portal")
}

func (s *Server) registerSubscriberPortal() {
	const tag = "Subscriber portal"
	security := auth.Permission{Capability: "subscriberCapability"}
	regAtomic(s, http.MethodGet, "/subscriber-portal", "get-subscriber-portal", tag, "Read subscriptions and analytics for the authenticated customer", security,
		func(ctx context.Context, in *struct {
			SubscriberHeader
			PageIn
		}) (*Out[api.SubscriberAnalytics], error) {
			a, err := s.subscriber(ctx, in.SubscriberHeader)
			if err != nil {
				return nil, err
			}
			row, err := s.store.SubscriberAnalytics(ctx, a.WorkspaceID, a.PublisherID, a.ID, true, in.params())
			if err != nil {
				return nil, s.featureError(err, "subscriber portal")
			}
			return out(*row), nil
		})
	type updateIn struct {
		SubscriberHeader
		SubscriptionID string `path:"subscription_id" format:"uuid"`
		Body           struct {
			Enabled bool `json:"enabled"`
		}
	}
	regAtomic(s, http.MethodPut, "/subscriber-portal/subscriptions/{subscription_id}", "update-subscriber-subscription", tag, "Pause or enable a subscription for the authenticated customer", security,
		func(ctx context.Context, in *updateIn) (*struct{}, error) {
			a, err := s.subscriber(ctx, in.SubscriberHeader)
			if err != nil {
				return nil, err
			}
			if err := s.store.SetSubscriptionEnabled(ctx, a.WorkspaceID, a.PublisherID, a.ID, in.SubscriptionID, in.Body.Enabled); err != nil {
				return nil, s.featureError(err, "subscription")
			}
			p := &auth.Principal{Kind: "subscriber", UserID: a.ID, WorkspaceID: a.WorkspaceID, Email: "subscriber portal"}
			ctx = context.WithValue(ctx, principalKey, p)
			return nil, s.audit(ctx, "publisher.subscription_state", "publisher_subscription", in.SubscriptionID, map[string]any{"enabled": in.Body.Enabled})
		}, status(http.StatusNoContent))
}
