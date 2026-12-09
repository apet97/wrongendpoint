package api

import "time"

type Publisher struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type PublisherCustomer struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type PublisherSubscription struct {
	ID            string     `json:"id"`
	CustomerID    string     `json:"customer_id"`
	DestinationID string     `json:"destination_id,omitempty"`
	Topic         string     `json:"topic"`
	Enabled       bool       `json:"enabled"`
	Deduplicates  bool       `json:"deduplicates"`
	RevokedAt     *time.Time `json:"revoked_at,omitempty"`
}
type SigningKeyIssue struct {
	ID     string `json:"id"`
	Secret string `json:"secret"`
}
type SubscriptionIssue struct {
	Subscription PublisherSubscription `json:"subscription"`
	Key          SigningKeyIssue       `json:"key"`
}
type Publication struct {
	ID            string    `json:"id"`
	Topic         string    `json:"topic"`
	DeliveryCount int       `json:"delivery_count"`
	CreatedAt     time.Time `json:"created_at"`
}
type PublisherDelivery struct {
	ID             string    `json:"id"`
	PublicationID  string    `json:"publication_id"`
	SubscriptionID string    `json:"subscription_id"`
	Status         string    `json:"status"`
	AttemptCount   int       `json:"attempt_count"`
	CreatedAt      time.Time `json:"created_at"`
}
type SubscriberAnalytics struct {
	NextCursor    string                  `json:"next_cursor,omitempty"`
	Customer      PublisherCustomer       `json:"customer"`
	Subscriptions []PublisherSubscription `json:"subscriptions"`
	Deliveries    []PublisherDelivery     `json:"deliveries"`
	Counts        map[string]int          `json:"counts"`
}
type CapabilityIssue struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

type PublisherKey struct {
	ID          string     `json:"id"`
	ActiveUntil *time.Time `json:"active_until,omitempty"`
}
