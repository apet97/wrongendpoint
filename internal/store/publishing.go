package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

var ErrPublisherWriteActive = errors.New("a reserved publication can still write")

var ErrFeatureBudget = errors.New("operation exceeds the available workspace capacity")

type ExecutionActor struct {
	Kind, ID, Session string
}

func featureDigest(parts ...string) string {
	b, _ := json.Marshal(parts)
	hash := sha256.Sum256(b)
	return hex.EncodeToString(hash[:])
}

func featureLock(ctx context.Context, q DBTX, ws string) error {
	_, err := q.Exec(ctx, "SELECT pg_advisory_xact_lock(762452,hashtext($1))", ws)
	return err
}

func currentExecutionGeneration(ctx context.Context, q DBTX) (string, error) {
	var generation string
	err := q.QueryRow(ctx, "SELECT coalesce(generation,bootstrap_generation) FROM execution_cutover").Scan(&generation)
	return generation, err
}

func liveExecutionActor(ctx context.Context, q DBTX, ws string, a ExecutionActor, scopes ...string) error {
	var ok bool
	err := q.QueryRow(ctx, `SELECT CASE $2::text WHEN 'user' THEN EXISTS (
		SELECT FROM sessions s JOIN users u ON u.id=s.user_id JOIN memberships m ON m.user_id=u.id
		JOIN workspaces w ON w.id=m.workspace_id
		WHERE w.id=$1 AND u.id=$3 AND s.id=$4 AND u.disabled_at IS NULL AND s.expires_at>clock_timestamp()
		  AND m.role IN ('member','admin','owner') AND (NOT w.require_mfa OR s.mfa_verified) FOR SHARE OF s,u,m,w)
		WHEN 'token' THEN EXISTS (
		SELECT FROM api_tokens t JOIN users u ON u.id=t.user_id JOIN memberships m ON m.user_id=u.id
		WHERE t.workspace_id=$1 AND m.workspace_id=$1 AND t.id=$3 AND u.disabled_at IS NULL
		  AND t.revoked_at IS NULL AND (t.expires_at IS NULL OR t.expires_at>clock_timestamp()) AND NOT t.approval_required
		  AND m.role IN ('member','admin','owner') AND ($5::text[] <@ t.scopes OR '*'=ANY(t.scopes)) FOR SHARE OF t,u,m)
		ELSE false END`, ws, a.Kind, a.ID, nullable(a.Session), scopes).Scan(&ok)
	if err == nil && !ok {
		return ErrExecutionApproval
	}
	return err
}

func publisherKeyContext(ws, id string) string { return "publisher-key:" + ws + ":" + id }
func publicationContext(ws, id string) string  { return "publication:" + ws + ":" + id }

func (s *Store) Publishers(ctx context.Context, ws string, p PageParams) (api.Page[api.Publisher], error) {

	limit := p.limit()
	rows, err := queryAll[api.Publisher](ctx, s.DB(ctx), `SELECT id,name FROM publishers WHERE workspace_id=$1 AND ($2::uuid IS NULL OR id<$2) ORDER BY id DESC LIMIT $3`, ws, nullable(p.Cursor), limit+1)
	return page(rows, limit, func(row api.Publisher) string { return row.ID }), err
}

func (s *Store) CreatePublisher(ctx context.Context, ws, name string) (*api.Publisher, error) {
	return queryOne[api.Publisher](ctx, s.DB(ctx), "INSERT INTO publishers(workspace_id,id,name) VALUES ($1,$2,$3) RETURNING id,name", ws, ids.New(), name)
}

func (s *Store) requirePublisher(ctx context.Context, ws, app string) error {
	var found bool
	err := s.DB(ctx).QueryRow(ctx, `SELECT EXISTS(SELECT FROM publishers WHERE workspace_id=$1 AND id=$2)`, ws, app).Scan(&found)
	if err == nil && !found {
		return ErrNotFound
	}
	return err
}

func (s *Store) PublisherTopics(ctx context.Context, ws, app string, p PageParams) (api.Page[string], error) {
	if err := s.requirePublisher(ctx, ws, app); err != nil {
		return api.Page[string]{}, err
	}
	limit := p.limit()
	rows, err := s.DB(ctx).Query(ctx, `SELECT topic FROM publisher_topics WHERE workspace_id=$1 AND publisher_id=$2
		AND topic>$3 ORDER BY topic LIMIT $4`, ws, app, p.Cursor, limit+1)
	if err != nil {
		return api.Page[string]{}, err
	}
	topics, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return page(topics, limit, func(topic string) string { return topic }), err
}

func (s *Store) AddPublisherTopic(ctx context.Context, ws, app, topic string) error {
	return affected(s.DB(ctx).Exec(ctx, `INSERT INTO publisher_topics(workspace_id,publisher_id,topic)
		SELECT workspace_id,id,$3 FROM publishers WHERE workspace_id=$1 AND id=$2`, ws, app, topic))
}

func (s *Store) PublisherCustomers(ctx context.Context, ws, app string, p PageParams) (api.Page[api.PublisherCustomer], error) {
	if err := s.requirePublisher(ctx, ws, app); err != nil {
		return api.Page[api.PublisherCustomer]{}, err
	}
	limit := p.limit()
	rows, err := queryAll[api.PublisherCustomer](ctx, s.DB(ctx), `SELECT id,name FROM publisher_customers WHERE workspace_id=$1 AND publisher_id=$2 AND ($3::uuid IS NULL OR id<$3) ORDER BY id DESC LIMIT $4`, ws, app, nullable(p.Cursor), limit+1)
	return page(rows, limit, func(row api.PublisherCustomer) string { return row.ID }), err
}

func (s *Store) CreatePublisherCustomer(ctx context.Context, ws, app, name string) (*api.PublisherCustomer, error) {
	return queryOne[api.PublisherCustomer](ctx, s.DB(ctx), `INSERT INTO publisher_customers(workspace_id,publisher_id,id,name)
		SELECT workspace_id,id,$3,$4 FROM publishers WHERE workspace_id=$1 AND id=$2 RETURNING id,name`, ws, app, ids.New(), name)
}

func (s *Store) IssueSubscriberPortal(ctx context.Context, ws, app, customer string) (api.CapabilityIssue, error) {
	token := "we_portal_" + ids.Token(32)
	issued := api.CapabilityIssue{Token: token}
	err := s.DB(ctx).QueryRow(ctx, `UPDATE publisher_customers SET portal_hash=$4,portal_generation=(SELECT coalesce(generation,bootstrap_generation) FROM execution_cutover),portal_expires=clock_timestamp()+interval '24 hours'
		WHERE workspace_id=$1 AND publisher_id=$2 AND id=$3 RETURNING portal_expires`, ws, app, customer, featureDigest(token)).Scan(&issued.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return issued, mapErr(err)
}

func (s *Store) RevokeSubscriberPortal(ctx context.Context, ws, app, customer string) error {
	return affected(s.DB(ctx).Exec(ctx, `UPDATE publisher_customers SET portal_hash=NULL,portal_generation=NULL,portal_expires=NULL
		WHERE workspace_id=$1 AND publisher_id=$2 AND id=$3`, ws, app, customer))
}

type SubscriberAuthority struct {
	WorkspaceID, PublisherID, ID string
}

func (s *Store) SubscriberPortal(ctx context.Context, token string) (*SubscriberAuthority, error) {
	return queryOne[SubscriberAuthority](ctx, s.DB(ctx), `SELECT workspace_id,publisher_id,id FROM publisher_customers p CROSS JOIN execution_cutover c
		WHERE portal_hash=$1 AND portal_expires>clock_timestamp() AND p.portal_generation=coalesce(c.generation,c.bootstrap_generation) FOR SHARE OF p`, featureDigest(token))
}

const publisherProof = `d.verification_method IN ('challenge','well_known') AND d.auth_type='none'
	AND NOT d.paused AND d.archived_at IS NULL
	AND destination_proven(d.verified_at,d.verification_method,d.proof_revision,d.dispatch_version)`

func (s *Store) CreatePublisherSubscription(ctx context.Context, ws, app, customer, destination, topic string, revision int64, dedup bool) (*api.SubscriptionIssue, error) {
	if err := featureLock(ctx, s.DB(ctx), ws); err != nil {
		return nil, err
	}
	row, err := queryOne[api.PublisherSubscription](ctx, s.DB(ctx), `INSERT INTO publisher_subscriptions
		(workspace_id,publisher_id,customer_id,id,destination_id,destination_revision,topic,deduplicates)
		SELECT d.workspace_id,$2,$3,$4,d.id,d.dispatch_version,$6,$7 FROM destinations d
		JOIN publisher_customers c ON c.workspace_id=d.workspace_id AND c.publisher_id=$2 AND c.id=$3
		JOIN publisher_topics t ON t.workspace_id=c.workspace_id AND t.publisher_id=c.publisher_id AND t.topic=$6
		WHERE d.workspace_id=$1 AND d.id=$5 AND d.dispatch_version=$8 AND `+publisherProof+`
		  AND (SELECT count(*) FROM publisher_subscriptions WHERE workspace_id=$1 AND publisher_id=$2 AND revoked_at IS NULL)<200 FOR SHARE OF d
		RETURNING id,customer_id,destination_id,topic,enabled,deduplicates,revoked_at`,
		ws, app, customer, ids.New(), destination, topic, dedup, revision)
	if err != nil {
		return nil, err
	}
	key, err := s.RotatePublisherKey(ctx, ws, app, row.ID, 0)
	return &api.SubscriptionIssue{Subscription: *row, Key: key}, err
}

func (s *Store) RotatePublisherKey(ctx context.Context, ws, app, sub string, overlap int) (api.SigningKeyIssue, error) {
	q := s.DB(ctx)
	if err := s.checkExecution(ctx, q); err != nil {
		return api.SigningKeyIssue{}, err
	}
	var locked string
	err := q.QueryRow(ctx, `SELECT id FROM publisher_subscriptions WHERE workspace_id=$1 AND publisher_id=$2 AND id=$3 AND revoked_at IS NULL FOR UPDATE`, ws, app, sub).Scan(&locked)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			err = ErrNotFound
		}
		return api.SigningKeyIssue{}, mapErr(err)
	}
	// Rotation leaves at most one overlap key. An explicit retirement ends
	// overlap immediately, including for old publications awaiting retry.
	var overlapExists bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT FROM publisher_signing_keys
		WHERE workspace_id=$1 AND publisher_id=$2 AND subscription_id=$3 AND active_until>clock_timestamp())`, ws, app, sub).Scan(&overlapExists); err != nil {
		return api.SigningKeyIssue{}, err
	}
	if overlapExists {
		return api.SigningKeyIssue{}, ErrConflict
	}
	if _, err := q.Exec(ctx, `UPDATE publisher_signing_keys SET active_until=clock_timestamp()+make_interval(secs=>$4)
		WHERE workspace_id=$1 AND publisher_id=$2 AND subscription_id=$3 AND active_until IS NULL`, ws, app, sub, overlap); err != nil {
		return api.SigningKeyIssue{}, mapErr(err)
	}
	id := ids.New()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return api.SigningKeyIssue{}, err
	}
	secret := "whsec_" + base64.StdEncoding.EncodeToString(raw)
	ct, err := s.Box.Seal([]byte(secret), publisherKeyContext(ws, id))
	if err != nil {
		return api.SigningKeyIssue{}, err
	}
	_, err = q.Exec(ctx, `INSERT INTO publisher_signing_keys(workspace_id,publisher_id,subscription_id,id,ciphertext) VALUES ($1,$2,$3,$4,$5)`, ws, app, sub, id, ct)
	return api.SigningKeyIssue{ID: id, Secret: secret}, err
}

func (s *Store) RetirePublisherKey(ctx context.Context, ws, app, sub, key string) error {
	return affected(s.DB(ctx).Exec(ctx, `DELETE FROM publisher_signing_keys WHERE workspace_id=$1 AND publisher_id=$2
		AND subscription_id=$3 AND id=$4 AND active_until IS NOT NULL`, ws, app, sub, key))
}

func (s *Store) SetSubscriptionEnabled(ctx context.Context, ws, app, customer, sub string, enabled bool) error {
	return affected(s.DB(ctx).Exec(ctx, `UPDATE publisher_subscriptions SET enabled=$5
		WHERE workspace_id=$1 AND publisher_id=$2 AND customer_id=$3 AND id=$4 AND revoked_at IS NULL`, ws, app, customer, sub, enabled))
}

func (s *Store) SubscriberAnalytics(ctx context.Context, ws, app, customer string, portal bool, params PageParams) (*api.SubscriberAnalytics, error) {
	q := s.DB(ctx)
	account, err := queryOne[api.PublisherCustomer](ctx, q, `SELECT id,name FROM publisher_customers
		WHERE workspace_id=$1 AND publisher_id=$2 AND id=$3`, ws, app, customer)
	if err != nil {
		return nil, err
	}
	const history = ` FROM deliveries d JOIN publisher_subscriptions s
		ON (s.workspace_id,s.publisher_id,s.id)=(d.workspace_id,d.publisher_id,d.subscription_id)
		WHERE d.workspace_id=$1 AND d.publisher_id=$2 AND s.customer_id=$3 AND d.trigger='publish'`
	limit := params.limit()
	deliveries, err := queryAll[api.PublisherDelivery](ctx, q, `SELECT d.id,d.publication_id,d.subscription_id,d.status,d.attempt_count,d.created_at`+
		history+` AND ($4::uuid IS NULL OR d.id<$4) ORDER BY d.id DESC LIMIT $5`, ws, app, customer, nullable(params.Cursor), limit+1)
	if err != nil {
		return nil, err
	}
	historyPage := page(deliveries, limit, func(d api.PublisherDelivery) string { return d.ID })
	related := make([]string, 0, len(historyPage.Items))
	for _, d := range historyPage.Items {
		related = append(related, d.SubscriptionID)
	}
	// Active subscriptions are bounded by the fan-out limit. Supply revoked
	// subscription metadata only for the displayed delivery page.
	subs, err := queryAll[api.PublisherSubscription](ctx, q, `SELECT id,customer_id,topic,
		CASE WHEN $4 THEN '' ELSE destination_id::text END AS destination_id,enabled,deduplicates,revoked_at
		FROM publisher_subscriptions WHERE workspace_id=$1 AND publisher_id=$2 AND customer_id=$3
		AND (revoked_at IS NULL OR id=ANY($5::uuid[])) ORDER BY id DESC`, ws, app, customer, portal, related)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	rows, err := q.Query(ctx, `SELECT d.status,count(*)`+history+` GROUP BY d.status`, ws, app, customer)
	if err != nil {
		return nil, err
	}
	var status string
	var count int
	_, err = pgx.ForEachRow(rows, []any{&status, &count}, func() error { counts[status] = count; return nil })
	return &api.SubscriberAnalytics{Customer: *account, Subscriptions: subs, Deliveries: historyPage.Items, NextCursor: historyPage.NextCursor, Counts: counts}, err
}

func (s *Store) Publications(ctx context.Context, ws, app string, p PageParams) (api.Page[api.Publication], error) {
	if err := s.requirePublisher(ctx, ws, app); err != nil {
		return api.Page[api.Publication]{}, err
	}
	limit := p.limit()
	rows, err := queryAll[api.Publication](ctx, s.DB(ctx), `SELECT id,topic,delivery_count,created_at FROM publications WHERE workspace_id=$1 AND publisher_id=$2 AND ($3::uuid IS NULL OR id<$3) ORDER BY id DESC LIMIT $4`, ws, app, nullable(p.Cursor), limit+1)
	return page(rows, limit, func(row api.Publication) string { return row.ID }), err
}

func (s *Store) Publish(ctx context.Context, ws, app string, actor ExecutionActor, key, topic, payload string) (*api.Publication, bool, error) {
	return s.publishForActor(ctx, ws, app, actor, key, topic, payload, nil)
}

func (s *Store) publishForActor(ctx context.Context, ws, app string, actor ExecutionActor, key, topic, payload string, root *workflowRunRow) (*api.Publication, bool, error) {
	q := s.DB(ctx)
	if err := s.checkExecution(ctx, q); err != nil {
		return nil, false, err
	}
	if err := featureLock(ctx, q, ws); err != nil {
		return nil, false, err
	}
	keyHash, requestHash := featureDigest(key), featureDigest(topic, payload)
	if root == nil {
		if err := liveExecutionActor(ctx, q, ws, actor, "publishing:send"); err != nil {
			return nil, false, err
		}
	} else {
		ok, err := workflowActorCurrent(ctx, q, ws, root.actor(), root.Source == "capture", "publishing:read", "publishing:send")
		if err != nil || !ok {
			if err == nil {
				err = ErrExecutionApproval
			}
			return nil, false, err
		}
		keyHash = "workflow:" + keyHash
	}
	var prior api.Publication
	var oldHash string
	err := q.QueryRow(ctx, `SELECT id,topic,delivery_count,created_at,request_hash FROM publications
		WHERE workspace_id=$1 AND publisher_id=$2 AND actor_kind=$3 AND actor_id=$4 AND start_hash=$5`,
		ws, app, actor.Kind, actor.ID, keyHash).Scan(&prior.ID, &prior.Topic, &prior.DeliveryCount, &prior.CreatedAt, &oldHash)
	switch {
	case err == nil && oldHash != requestHash:
		return nil, false, ErrEffectKeyConflict
	case err == nil:
		return &prior, false, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, false, err
	}
	var recent, minute int
	err = q.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE created_at>clock_timestamp()-interval '1 minute') FROM publications
		WHERE workspace_id=$1 AND created_at>clock_timestamp()-interval '24 hours'`, ws).Scan(&recent, &minute)
	if err != nil {
		return nil, false, err
	}
	if recent >= 1000 || minute >= 60 {
		return nil, false, ErrFeatureBudget
	}
	gen, err := currentExecutionGeneration(ctx, q)
	if err != nil {
		return nil, false, err
	}
	id := ids.New()
	// Validate and construct the wire representation once. Retries read the
	// sealed bytes directly, including insignificant whitespace in data.
	wire := append([]byte(`{"id":"`+id+`","type":"`+topic+`","data":`), []byte(payload)...)
	wire = append(wire, '}')
	ciphertext, err := s.Box.Seal(wire, publicationContext(ws, id))
	if err != nil {
		return nil, false, err
	}
	p, err := queryOne[api.Publication](ctx, q, `INSERT INTO publications
		(workspace_id,publisher_id,id,actor_kind,actor_id,session_id,generation,start_hash,request_hash,topic,payload_ciphertext)
		SELECT workspace_id,publisher_id,$3,$4,$5,$6,$7,$8,$9,topic,$11 FROM publisher_topics
		WHERE workspace_id=$1 AND publisher_id=$2 AND topic=$10 RETURNING id,topic,delivery_count,created_at`,
		ws, app, id, actor.Kind, actor.ID, nullable(actor.Session), gen, keyHash, requestHash, topic, ciphertext)
	if err != nil {
		return nil, false, err
	}
	targets, err := queryAll[api.PublisherSubscription](ctx, q, `SELECT s.id,s.customer_id,s.destination_id,s.topic,s.enabled,s.deduplicates,s.revoked_at
		FROM publisher_subscriptions s JOIN destinations d ON (d.workspace_id,d.id)=(s.workspace_id,s.destination_id)
		WHERE s.workspace_id=$1 AND s.publisher_id=$2 AND s.topic=$3 AND s.enabled AND s.revoked_at IS NULL AND d.dispatch_version=s.destination_revision
		AND `+publisherProof+` ORDER BY s.id FOR SHARE OF s,d`, ws, app, topic)
	if err != nil {
		return nil, false, err
	}
	var outstanding int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM deliveries WHERE workspace_id=$1 AND trigger='publish' AND (status IN ('pending','running') OR (status='held' AND updated_at>clock_timestamp()-interval '24 hours'))`, ws).Scan(&outstanding); err != nil {
		return nil, false, err
	}
	if outstanding+len(targets) > 4000 || root != nil && len(targets) > root.Remaining {
		return nil, false, ErrFeatureBudget
	}
	b := &pgx.Batch{}
	for _, sub := range targets {
		b.Queue(`INSERT INTO deliveries(id,workspace_id,destination_id,destination_version,trigger,status,max_attempts,
			next_attempt_at,deadline_at,publisher_id,publication_id,subscription_id)
			SELECT $3,workspace_id,destination_id,destination_revision,'publish','pending',
			CASE WHEN deduplicates THEN 4 ELSE 1 END,clock_timestamp(),clock_timestamp()+interval '24 hours',$2,$4,id
			FROM publisher_subscriptions WHERE workspace_id=$1 AND publisher_id=$2 AND id=$5`, ws, app, ids.New(), id, sub.ID)
	}
	if b.Len() != 0 {
		if err := q.SendBatch(ctx, b).Close(); err != nil {
			return nil, false, err
		}
	}
	p.DeliveryCount = len(targets)
	_, err = q.Exec(ctx, `UPDATE publications SET delivery_count=$4 WHERE workspace_id=$1 AND publisher_id=$2 AND id=$3`, ws, app, id, p.DeliveryCount)
	return p, true, err
}

type PublisherWire struct {
	Body         []byte
	Secrets      []string
	Deduplicates bool
	KeyIDs       []string
}

// PublisherWire locks the exact subscription version and active signing keys.
// Call in the same transaction as ReserveRenderedDeliveryTransmission.
func (s *Store) PublisherWire(ctx context.Context, c *ClaimedDelivery) (*PublisherWire, error) {
	q := s.DB(ctx)
	var pub string
	var ct []byte
	var w PublisherWire
	var a ExecutionActor
	err := q.QueryRow(ctx, `SELECT p.id,p.payload_ciphertext,s.deduplicates,p.actor_kind,p.actor_id,coalesce(p.session_id::text,'')
		FROM deliveries x JOIN publications p ON (p.workspace_id,p.publisher_id,p.id)=(x.workspace_id,x.publisher_id,x.publication_id)
		JOIN publisher_subscriptions s ON (s.workspace_id,s.publisher_id,s.id)=(x.workspace_id,x.publisher_id,x.subscription_id)
		JOIN destinations d ON (d.workspace_id,d.id)=(x.workspace_id,x.destination_id)
		CROSS JOIN execution_cutover e
		WHERE x.workspace_id=$1 AND x.id=$2 AND x.trigger='publish' AND x.deadline_at>clock_timestamp() AND s.enabled AND s.revoked_at IS NULL
		AND s.destination_id=d.id AND s.topic=p.topic AND s.destination_revision=x.destination_version AND x.destination_version=d.dispatch_version
		AND p.generation=coalesce(e.generation,e.bootstrap_generation) AND p.payload_ciphertext IS NOT NULL
		AND p.created_at>clock_timestamp()-interval '24 hours' AND `+publisherProof+` FOR SHARE OF s,d,p`,
		c.WorkspaceID, c.ID).Scan(&pub, &ct, &w.Deduplicates, &a.Kind, &a.ID, &a.Session)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			err = ErrNotFound
		}
		return nil, mapErr(err)
	}
	var workflowOwned bool
	if err := q.QueryRow(ctx, `SELECT EXISTS(SELECT FROM workflow_steps WHERE workspace_id=$1 AND publication_id=$2)`, c.WorkspaceID, pub).Scan(&workflowOwned); err != nil {
		return nil, err
	}
	if workflowOwned {
		if err := s.workflowDeliveryAuthority(ctx, q, c, false); err != nil {
			return nil, err
		}
	} else if err := liveExecutionActor(ctx, q, c.WorkspaceID, a, "publishing:send"); err != nil {
		return nil, err
	}
	type key struct {
		ID         string
		Ciphertext []byte
	}
	keys, err := queryAll[key](ctx, q, `SELECT k.id,k.ciphertext FROM publisher_signing_keys k JOIN deliveries x
		ON (x.workspace_id,x.publisher_id,x.subscription_id)=(k.workspace_id,k.publisher_id,k.subscription_id)
		WHERE x.workspace_id=$1 AND x.id=$2 AND (k.active_until IS NULL OR k.active_until>clock_timestamp())
		ORDER BY k.active_until NULLS FIRST FOR SHARE OF k`, c.WorkspaceID, c.ID)
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, ErrDestinationBinding
	}
	for _, k := range keys {
		raw, err := s.Box.Open(k.Ciphertext, publisherKeyContext(c.WorkspaceID, k.ID))
		if err != nil {
			return nil, err
		}
		w.Secrets = append(w.Secrets, string(raw))
		w.KeyIDs = append(w.KeyIDs, k.ID)
	}
	w.Body, err = s.Box.Open(ct, publicationContext(c.WorkspaceID, pub))
	return &w, err
}

// ArmPublisherWrite records the exact key set under the corresponding
// subscription and destination locks in the reservation transaction.
func (s *Store) ArmPublisherWrite(ctx context.Context, c *ClaimedDelivery, ids []string) error {
	return affected(s.DB(ctx).Exec(ctx, `UPDATE delivery_attempts SET publisher_write_until=lease_expires_at,publisher_key_ids=$4
		WHERE workspace_id=$1 AND delivery_id=$2 AND id=$3 AND transmission_reserved_at IS NOT NULL`, c.WorkspaceID, c.ID, c.AttemptID, ids))
}

func (s *Store) FinishPublisherWrite(ctx context.Context, c *ClaimedDelivery) error {
	return affected(s.DB(ctx).Exec(ctx, `UPDATE delivery_attempts SET publisher_write_until=NULL,publisher_key_ids=NULL
		WHERE workspace_id=$1 AND delivery_id=$2 AND id=$3`, c.WorkspaceID, c.ID, c.AttemptID))
}

// GuardPublisherAttempt keeps the exact charged attempt live through its write.
func (s *Store) GuardPublisherAttempt(ctx context.Context, c *ClaimedDelivery, worker string, keys []string) error {
	q := s.DB(ctx)
	if err := s.checkExecution(ctx, q); err != nil {
		return err
	}
	var reserved int
	err := q.QueryRow(ctx, `SELECT 1 FROM deliveries x JOIN delivery_attempts a ON (a.workspace_id,a.delivery_id)=(x.workspace_id,x.id)
		WHERE x.workspace_id=$1 AND x.id=$2 AND x.status='running' AND x.lease_owner=$3 AND x.attempt_count=$4
		AND a.id=$5 AND a.worker_id=$3 AND a.transmission_revision=$6 AND a.status='running'
		AND a.publisher_write_until>clock_timestamp() AND a.publisher_key_ids @> $7::uuid[]
        AND x.lease_expires_at>clock_timestamp() AND NOT EXISTS(SELECT FROM delivery_upgrade_holds h WHERE h.delivery_id=x.id AND h.settled_at IS NULL)
		FOR SHARE OF x,a`, c.WorkspaceID, c.ID, worker, c.Attempt, c.AttemptID, c.Dest.DispatchVersion, keys).Scan(&reserved)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrDestinationBinding
	}
	return err
}

func (s *Store) RetryPublisherDelivery(ctx context.Context, ws, app, customer, id string) error {
	q := s.DB(ctx)
	if err := s.checkExecution(ctx, q); err != nil {
		return err
	}
	if err := featureLock(ctx, q, ws); err != nil {
		return err
	}
	var outstanding int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM deliveries WHERE workspace_id=$1 AND trigger='publish'
		AND (status IN ('pending','running') OR (status='held' AND updated_at>clock_timestamp()-interval '24 hours'))`, ws).Scan(&outstanding); err != nil {
		return err
	}
	if outstanding >= 4000 {
		return ErrFeatureBudget
	}
	if _, err := q.Exec(ctx, `SELECT set_config('wrongendpoint.reviewed_retry','1',true)`); err != nil {
		return err
	}
	return affected(q.Exec(ctx, `WITH reviewed AS MATERIALIZED (
		SELECT x.id FROM deliveries x JOIN publisher_subscriptions s ON (s.workspace_id,s.publisher_id,s.id)=(x.workspace_id,x.publisher_id,x.subscription_id)
		JOIN publications p ON (p.workspace_id,p.publisher_id,p.id)=(x.workspace_id,x.publisher_id,x.publication_id)
		JOIN destinations d ON (d.workspace_id,d.id)=(x.workspace_id,x.destination_id)
		WHERE x.workspace_id=$1 AND x.publisher_id=$2 AND x.id=$4 AND s.customer_id=$3 AND x.trigger='publish'
		AND x.status='dead' AND x.deadline_at>clock_timestamp() AND x.manual_retries<2 AND s.enabled AND s.revoked_at IS NULL AND s.deduplicates
		AND s.destination_id=d.id AND s.destination_revision=x.destination_version AND x.destination_version=d.dispatch_version
		AND p.payload_ciphertext IS NOT NULL AND p.created_at>clock_timestamp()-interval '24 hours'
		AND `+publisherProof+` FOR SHARE OF s,d,p FOR NO KEY UPDATE OF x
	)
	UPDATE deliveries x SET status='pending',next_attempt_at=clock_timestamp(),updated_at=clock_timestamp(),
		completed_at=NULL,manual_retries=manual_retries+1,max_attempts=attempt_count+1
		FROM reviewed WHERE x.id=reviewed.id`, ws, app, customer, id))
}

func (s *Store) AbandonPublisherHold(ctx context.Context, ws, app, customer, id string) (string, error) {
	var attempt string
	err := s.DB(ctx).QueryRow(ctx, `UPDATE deliveries x SET status='cancelled',completed_at=clock_timestamp(),
		updated_at=clock_timestamp(),last_error_kind='abandoned',last_error='outcome remains unknown'
		FROM publisher_subscriptions s WHERE x.workspace_id=$1 AND x.publisher_id=$2 AND x.id=$4 AND x.trigger='publish'
		AND (s.workspace_id,s.publisher_id,s.id,s.customer_id)=(x.workspace_id,x.publisher_id,x.subscription_id,$3)
		AND x.status='held' AND NOT EXISTS(SELECT FROM delivery_attempts a WHERE a.delivery_id=x.id AND a.lease_expires_at>clock_timestamp())
		RETURNING coalesce((SELECT id::text FROM delivery_attempts a WHERE a.delivery_id=x.id
			AND a.transmission_reserved_at IS NOT NULL ORDER BY attempt DESC LIMIT 1),'')`, ws, app, customer, id).Scan(&attempt)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return attempt, mapErr(err)
}

func (s *Store) PublisherKeys(ctx context.Context, ws, app, sub string) ([]api.PublisherKey, error) {
	var present bool
	err := s.DB(ctx).QueryRow(ctx, `SELECT EXISTS(SELECT FROM publisher_subscriptions WHERE workspace_id=$1 AND publisher_id=$2 AND id=$3)`, ws, app, sub).Scan(&present)
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, ErrNotFound
	}

	return queryAll[api.PublisherKey](ctx, s.DB(ctx), `SELECT id,active_until FROM publisher_signing_keys
		WHERE workspace_id=$1 AND publisher_id=$2 AND subscription_id=$3
		  AND (active_until IS NULL OR active_until>clock_timestamp()) ORDER BY active_until NULLS FIRST`, ws, app, sub)
}

func (s *Store) RevokePublisherSubscription(ctx context.Context, ws, app, sub string) error {
	q := s.DB(ctx)
	if err := affected(q.Exec(ctx, `UPDATE publisher_subscriptions SET revoked_at=clock_timestamp(),enabled=false
		WHERE workspace_id=$1 AND publisher_id=$2 AND id=$3 AND revoked_at IS NULL`, ws, app, sub)); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `DELETE FROM publisher_signing_keys WHERE workspace_id=$1 AND publisher_id=$2 AND subscription_id=$3`, ws, app, sub)
	return err
}
