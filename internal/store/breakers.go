package store

import (
	"context"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
	"time"
)

func setBreaker(ctx context.Context, db DBTX, id string, policy *api.CircuitBreaker) error {
	if policy == nil {
		return nil
	}
	if _, err := db.Exec(ctx, `select pg_advisory_xact_lock($1,hashtext($2))`, claimLockClass, id); err != nil {
		return err
	}
	if policy.ConsecutiveFailures == 0 {
		_, err := db.Exec(ctx, `delete from destination_breakers where destination_id=$1`, id)
		return err
	}
	_, err := db.Exec(ctx, `insert into destination_breakers(destination_id,threshold,cooldown,generation) values($1,$2,$3,$4)
 on conflict(destination_id) do update set threshold=excluded.threshold,cooldown=excluded.cooldown,generation=excluded.generation,streak=0,open_until=null,probe_id=null,probe_until=null where (destination_breakers.threshold,destination_breakers.cooldown) is distinct from (excluded.threshold,excluded.cooldown)`, id, policy.ConsecutiveFailures, policy.CooldownSeconds, ids.New())
	return err
}

type breakerGate struct {
	Generation            string
	OpenUntil, ProbeUntil *time.Time
	Now                   time.Time
}

func (b *breakerGate) capacity(max, occupied int) int {
	if b == nil || b.OpenUntil == nil {
		return max
	}
	if b.OpenUntil.After(b.Now) || (b.ProbeUntil != nil && b.ProbeUntil.After(b.Now)) || occupied > 0 {
		return 0
	}
	return min(1, max)
}
func recordBreakerOutcome(ctx context.Context, tx pgx.Tx, c *ClaimedDelivery, ok bool) error {
	g := c.Dest.gate
	if g == nil {
		return nil
	}
	_, err := tx.Exec(ctx, `update destination_breakers set
 streak=case when $4 then 0 else least(threshold,streak+1) end,
 open_until=case when not $4 and (open_until is not null or streak+1>=threshold) then clock_timestamp()+cooldown*interval '1 second' end,
 generation=case when open_until is not null or (not $4 and streak+1>=threshold) then $5 else generation end,
 probe_id=null,probe_until=null
 where destination_id=$1 and generation=$2 and (open_until is null or probe_id=$3)`, c.Dest.ID, g.Generation, c.AttemptID, ok, ids.New())
	return err
}
