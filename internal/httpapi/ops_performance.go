package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func (s *Server) performanceError(err error) error {
	if errors.Is(err, store.ErrPerformanceLimits) {
		return errInvalid("stages", "The profile or grant exceeds available rate, duration, concurrency, timeout, transmission or storage limits.")
	}
	return s.featureError(err, "performance workload")
}

func (s *Server) registerPerformance() {
	const tag = "Performance"
	read := perm(api.RoleViewer, "performance:read")
	manage := perm(api.RoleAdmin, "performance:manage")
	load := perm(api.RoleMember, "performance:load")
	reg(s, http.MethodGet, "/performance/grants/{id}", "get-performance-grant", tag, "Read the load grant for a destination", read,
		func(ctx context.Context, in *IDIn) (*Out[api.PerformanceGrant], error) {
			p := mustPrincipal(ctx)
			if err := workflowGrant(p, "destinations:read"); err != nil {
				return nil, err
			}
			g, err := s.store.PerformanceGrant(ctx, p.WorkspaceID, in.ID, false)
			if err != nil {
				return nil, s.performanceError(err)
			}
			return out(*g), nil
		})
	type grantIn struct {
		IDIn
		Body api.PerformanceGrantInput
	}
	regAtomic(s, http.MethodPut, "/performance/grants/{id}", "save-performance-grant", tag, "Set a revision-bound load grant for a proven destination", manage,
		func(ctx context.Context, in *grantIn) (*Out[api.PerformanceGrant], error) {
			p := mustPrincipal(ctx)
			if p.IsDemo {
				return nil, errForbidden("Load grants require a regular workspace.")
			}
			if err := workflowGrant(p, "destinations:read", "destinations:write"); err != nil {
				return nil, err
			}
			d, err := s.store.GetDestination(ctx, p.WorkspaceID, in.ID, true)
			if in.Body.Enabled {
				d, _, err = s.verificationReceiver(ctx, p.WorkspaceID, in.ID, in.Body.Method)
			}
			if err != nil {
				return nil, s.performanceError(err)
			}
			g, err := s.store.SetPerformanceGrant(ctx, p.WorkspaceID, d, in.Body)
			if err != nil {
				return nil, s.performanceError(err)
			}
			if err = s.audit(ctx, "performance.grant", "destination", in.ID, map[string]any{"revision": g.Revision, "enabled": g.Enabled}); err != nil {
				return nil, err
			}
			return out(*g), nil
		})
	reg(s, http.MethodGet, "/performance/profiles", "list-performance-profiles", tag, "List saved performance profiles", read,
		func(ctx context.Context, _ *struct{}) (*Out[[]api.PerformanceProfile], error) {
			p := mustPrincipal(ctx)
			if err := workflowGrant(p, "destinations:read"); err != nil {
				return nil, err
			}
			rows, err := s.store.PerformanceProfiles(ctx, p.WorkspaceID)
			return out(rows), s.performanceError(err)
		})
	reg(s, http.MethodGet, "/performance/profiles/{id}", "get-performance-profile", tag, "Reload an immutable profile revision", read,
		func(ctx context.Context, in *contractRevisionIn) (*Out[api.PerformanceProfile], error) {
			p := mustPrincipal(ctx)
			if err := workflowGrant(p, "destinations:read"); err != nil {
				return nil, err
			}
			row, err := s.store.PerformanceProfile(ctx, p.WorkspaceID, in.ID, in.Revision)
			if err != nil {
				return nil, s.performanceError(err)
			}
			return out(*row), nil
		})
	regAtomic(s, http.MethodPost, "/performance/profiles", "create-performance-profile", tag, "Save a bounded performance profile", manage,
		func(ctx context.Context, in *struct{ Body api.PerformanceProfileInput }) (*Out[api.PerformanceProfile], error) {
			return s.savePerformanceProfile(ctx, "", 0, in.Body)
		}, status(http.StatusCreated))
	type reviseIn struct {
		IDIn
		Revision int64 `query:"revision" required:"true" minimum:"1"`
		Body     api.PerformanceProfileInput
	}
	regAtomic(s, http.MethodPut, "/performance/profiles/{id}", "revise-performance-profile", tag, "Create a performance profile revision", manage,
		func(ctx context.Context, in *reviseIn) (*Out[api.PerformanceProfile], error) {
			if _, err := s.store.PerformanceProfile(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, 0); err != nil {
				return nil, s.performanceError(err)
			}
			return s.savePerformanceProfile(ctx, in.ID, in.Revision, in.Body)
		})
	type startIn struct {
		IDIn
		Key  string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"200"`
		Body api.PerformanceStartInput
	}
	regAtomic(s, http.MethodPost, "/performance/profiles/{id}/runs", "start-performance-run", tag, "Run a pinned performance profile", load,
		func(ctx context.Context, in *startIn) (*Out[performanceRunStart], error) {
			p := mustPrincipal(ctx)
			if p.IsDemo {
				return nil, errForbidden("Performance runs require a regular workspace.")
			}
			if err := workflowGrant(p, "performance:read", "destinations:read"); err != nil {
				return nil, err
			}
			key := digest([]byte(in.Key))
			actor := executionActor(p)
			if prior, err := s.store.ExistingPerformanceRun(ctx, p.WorkspaceID, actor, key); err == nil {
				if prior.Profile.ID != in.ID || prior.Profile.Revision != in.Body.Revision {
					return nil, s.performanceError(store.ErrEffectKeyConflict)
				}
				return out(runStart(prior)), nil
			} else if !errors.Is(err, store.ErrNotFound) {
				return nil, s.performanceError(err)
			}
			profile, err := s.store.PerformanceProfile(ctx, p.WorkspaceID, in.ID, in.Body.Revision)
			if err != nil {
				return nil, s.performanceError(err)
			}
			d, _, err := s.verificationReceiver(ctx, p.WorkspaceID, profile.DestinationID, profile.Method)
			if err != nil {
				return nil, s.performanceError(err)
			}
			plan, length, err := store.PerformancePlan(profile.Stages)
			if err != nil {
				return nil, s.performanceError(err)
			}
			run, fresh, err := s.store.BeginPerformanceRun(ctx, p.WorkspaceID, actor, key, *profile, d, plan, length)
			if err != nil {
				return nil, s.performanceError(err)
			}
			if fresh {
				if err := s.audit(ctx, "performance.start", "performance_run", run.ID, map[string]any{"profile_id": profile.ID, "revision": profile.Revision, "destination_id": d.ID}); err != nil {
					return nil, err
				}
			}
			return out(runStart(run)), nil
		}, status(http.StatusAccepted))
	type historyIn struct {
		IDIn
		PageIn
	}
	reg(s, http.MethodGet, "/performance/profiles/{id}/runs", "list-performance-runs", tag, "List run receipts for a profile", read,
		func(ctx context.Context, in *historyIn) (*Out[api.Page[performanceRunStart]], error) {
			p := mustPrincipal(ctx)
			if err := workflowGrant(p, "destinations:read"); err != nil {
				return nil, err
			}
			rows, err := s.store.PerformanceRunHistory(ctx, p.WorkspaceID, in.ID, in.params())
			if err != nil {
				return nil, s.performanceError(err)
			}
			result := make([]performanceRunStart, 0, len(rows.Items))
			for _, row := range rows.Items {
				result = append(result, runStart(&row))
			}
			return out(api.Page[performanceRunStart]{Items: result, NextCursor: rows.NextCursor, HasMore: rows.HasMore}), nil
		})
	reg(s, http.MethodGet, "/performance/runs/{id}", "get-performance-run", tag, "Read measured populations and logical request samples", read,
		func(ctx context.Context, in *IDIn) (*Out[api.PerformanceRun], error) {
			p := mustPrincipal(ctx)
			if err := workflowGrant(p, "destinations:read"); err != nil {
				return nil, err
			}
			run, err := s.store.PerformanceRun(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.performanceError(err)
			}
			return out(*run), nil
		})
	regAtomic(s, http.MethodPost, "/performance/runs/{id}/cancel", "cancel-performance-run", tag, "Stop starting requests for an active performance run", manage,
		func(ctx context.Context, in *IDIn) (*struct{}, error) {
			if err := s.store.CancelPerformanceRun(ctx, mustPrincipal(ctx).WorkspaceID, in.ID); err != nil {
				return nil, s.performanceError(err)
			}
			return nil, s.audit(ctx, "performance.cancel", "performance_run", in.ID, nil)
		}, status(http.StatusNoContent))
	type compareIn struct {
		IDIn
		Baseline string `query:"baseline" format:"uuid" required:"true"`
	}
	reg(s, http.MethodGet, "/performance/runs/{id}/comparison", "compare-performance-runs", tag, "Compare tail latency for matched complete runs", read,
		func(ctx context.Context, in *compareIn) (*Out[api.PerformanceComparison], error) {
			p := mustPrincipal(ctx)
			if err := workflowGrant(p, "destinations:read"); err != nil {
				return nil, err
			}
			before, err := s.store.PerformanceRun(ctx, p.WorkspaceID, in.Baseline)
			if err != nil {
				return nil, s.performanceError(err)
			}
			after, err := s.store.PerformanceRun(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.performanceError(err)
			}
			return out(store.ComparePerformance(before, after)), nil
		})
}

type performanceRunStart struct {
	ID              string     `json:"id" format:"uuid"`
	ProfileRevision int64      `json:"profile_revision"`
	StartsAt        time.Time  `json:"starts_at"`
	CompletedAt     *time.Time `json:"completed_at,omitempty"`
	Cancelled       bool       `json:"cancelled"`
}

func runStart(r *api.PerformanceRun) performanceRunStart {
	return performanceRunStart{r.ID, r.Profile.Revision, r.StartsAt, r.CompletedAt, r.Cancelled}
}

func (s *Server) savePerformanceProfile(ctx context.Context, id string, rev int64, input api.PerformanceProfileInput) (*Out[api.PerformanceProfile], error) {
	p := mustPrincipal(ctx)
	if p.IsDemo {
		return nil, errForbidden("Performance profiles require a regular workspace.")
	}
	if err := workflowGrant(p, "destinations:read"); err != nil {
		return nil, err
	}
	input.Name = strings.TrimSpace(input.Name)
	if input.Name == "" {
		return nil, errInvalid("name", "Choose a profile name.")
	}
	plan, _, err := store.PerformancePlan(input.Stages)
	if err != nil {
		return nil, s.performanceError(err)
	}
	grant, err := s.store.PerformanceGrant(ctx, p.WorkspaceID, input.DestinationID, false)
	if errors.Is(err, store.ErrNotFound) {
		err = store.ErrDestinationBinding
	}
	if err != nil {
		return nil, s.performanceError(err)
	}
	d, _, err := s.verificationReceiver(ctx, p.WorkspaceID, input.DestinationID, grant.Method)
	if err != nil {
		return nil, s.performanceError(err)
	}
	profile := api.PerformanceProfile{PerformanceProfileInput: input, ID: id, Revision: rev}
	if err = s.store.BindPerformanceProfile(ctx, p.WorkspaceID, d, &profile, len(plan)); err != nil {
		return nil, s.performanceError(err)
	}
	row, err := s.store.SavePerformanceProfile(ctx, p.WorkspaceID, profile)
	if err != nil {
		return nil, s.performanceError(err)
	}
	if err = s.audit(ctx, "performance.profile_save", "performance_profile", row.ID, map[string]any{"revision": row.Revision}); err != nil {
		return nil, err
	}
	return out(*row), nil
}

// SQL owns admission, concurrency and recovery. This limiter only bounds the
// number of goroutines one worker process gives to the shared execution path.
func (s *Server) RunPerformance(ctx context.Context) {
	var workers sync.WaitGroup
	defer workers.Wait()
	slots := make(chan struct{}, 16)
	ticker := time.NewTimer(0)
	defer ticker.Stop()
	recovery := time.NewTicker(100 * time.Millisecond)
	defer recovery.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-recovery.C:
			if err := s.store.RecoverPerformance(ctx); err != nil && ctx.Err() == nil {
				s.log.Warn("recover performance runs", "error", err)
			}
		case <-ticker.C:
			next := 10 * time.Millisecond
			for len(slots) < cap(slots) && ctx.Err() == nil {
				work, err := s.store.ClaimPerformanceSample(ctx)
				if err != nil {
					if !errors.Is(err, store.ErrNotFound) && ctx.Err() == nil {
						s.log.Warn("claim performance sample", "error", err)
					}
					if !s.store.PerformanceDueSoon(ctx) {
						next = 200 * time.Millisecond
					}
					break
				}
				slots <- struct{}{}
				workers.Add(1)
				go func() {
					defer workers.Done()
					defer func() { <-slots }()
					s.executePerformanceSample(ctx, *work)
				}()
			}
			ticker.Reset(next)
		}
	}
}

func (s *Server) executePerformanceSample(workerCtx context.Context, w store.PerformanceWork) {
	ctx, cancel := context.WithCancel(workerCtx)
	defer cancel()
	go func() {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				stopped, err := s.store.PerformanceCancelled(ctx, w)
				if stopped || err != nil {
					cancel()
					return
				}
			}
		}
	}()
	finish := func(ctx context.Context, outcome string, first, observed time.Time) error {
		var elapsed *int64
		if !first.IsZero() && outcome != "unknown" {
			n := observed.Sub(first).Microseconds()
			elapsed = &n
		}
		return s.store.FinishPerformanceSample(ctx, w, outcome, observed, elapsed)
	}
	save := func(outcome string, first time.Time) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if err := finish(ctx, outcome, first, time.Now()); err != nil {
			s.log.Warn("settle performance sample", "run_id", w.RunID, "error", err)
		}
	}
	profile := w.Profile
	d, err := s.store.GetDestination(ctx, w.WorkspaceID, profile.DestinationID, true)
	if err != nil || (d.DispatchVersion != profile.DestinationRevision || d.TimeoutMs != profile.DestinationTimeoutMs) {
		save("refused", time.Time{})
		return
	}
	u, err := s.verificationURL(d)
	if err != nil {
		save("refused", time.Time{})
		return
	}
	var first time.Time
	actor := w.Actor()
	for attempt := 1; attempt <= 2; attempt++ {
		start := store.SynchronousStart{
			StartIdentity: store.StartIdentity{WorkspaceID: w.WorkspaceID, Actor: actor.Kind + ":" + actor.ID,
				Key: fmt.Sprintf("performance:%s:%d:%d", w.RunID, w.Ordinal, attempt), RequestHash: []byte(digest([]byte(profile.DestinationID)))},
			ActorKind: actor.Kind, ActorID: actor.ID, SessionID: actor.Session, Scope: "performance:load",
		}
		start.DispatchDeadline = w.DispatchBy
		if attempt == 2 {
			start.DispatchDeadline = w.DispatchBy.Add(store.PerformanceDispatchWindow)
		}
		start.Prepare = func(ctx context.Context, operation string) (context.Context, error) {
			return ctx, s.store.ReservePerformanceSample(ctx, w, attempt, operation)
		}
		start.Reserve = func(ctx context.Context) error {
			return s.store.ChargePerformanceReservation(ctx, w)
		}
		start.BeforeSend = func(ctx context.Context, operation string) error {
			if wait := time.Until(w.DueAt); wait > 0 {
				return &store.PerformancePaced{Wait: wait}
			}
			err := s.store.MarkPerformanceDispatch(ctx, w, operation)
			var paced *store.PerformancePaced
			if err != nil && !errors.As(err, &paced) {
				s.log.Debug("performance dispatch denied after reservation", "run_id", w.RunID, "sample", w.Ordinal, "error", err)
			}
			return err
		}
		req := s.verificationRequest(u, profile.Method, nil)
		req.MaxResponseBytes = 4096
		start.WireBytes = req.MaxResponseBytes
		req.Headers = append(req.Headers, [2]string{"X-Wrongendpoint-Performance-Request-Id", fmt.Sprintf("%s:%d", w.RunID, w.Ordinal)})
		retry := false
		result, err := delivery.SendPreparedDestination(ctx, s.store, s.outbound, start, d.ID, d.DispatchVersion, true, &req,
			func(txCtx context.Context, result delivery.ReceiverResult) error {
				reply, wireErr := result.Response, result.SendError
				if !result.StartedAt.IsZero() {
					if err := s.store.RecordPerformanceInvocation(txCtx, w, result.Operation.ID, result.StartedAt, result.RequestWritten); err != nil {
						return err
					}
					if first.IsZero() {
						first = result.StartedAt
					}
				}
				settle := func(outcome string) error { return finish(txCtx, outcome, first, result.ObservedAt) }
				switch {
				case first.IsZero():
					return settle("refused")
				case wireErr != nil:
					outcome := "failed"
					switch verificationErrorKind(wireErr) {
					case outbound.KindTimeout:
						outcome = "timeout"
					case outbound.KindCanceled:
						outcome = "cancelled"
					}
					if errors.Is(wireErr, store.ErrPerformanceStopped) && ctx.Err() != nil {
						outcome = "cancelled"
					}
					return settle(outcome)
				case reply.Truncated || reply.Termination != "":
					return settle("failed")
				case reply.Status == http.StatusServiceUnavailable && profile.Retry503 && attempt == 1:
					retry = true
					return nil
				case reply.Status >= 200 && reply.Status < 300:
					return settle("succeeded")
				default:
					return settle("failed")
				}
			})
		if err != nil {
			s.log.Debug("performance reservation refused", "run_id", w.RunID, "sample", w.Ordinal, "error", err)
			outcome := "refused"
			if !first.IsZero() {
				outcome = "failed"
				if ctx.Err() != nil {
					outcome = "cancelled"
				}
			}
			save(outcome, first)
			return
		}
		if !result.Dispatched {
			// A possibly accepted transmission has its own durable receipt.
			// Recovery can close the sample but cannot authorize a repeat.
			if result.StartedAt.IsZero() {
				save("unknown", first)
				return
			}
			settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			if first.IsZero() {
				first = result.StartedAt
			}
			if err := s.store.Atomic(settle, func(txCtx context.Context) error {
				if err := s.store.RecordPerformanceInvocation(txCtx, w, result.Operation.ID, result.StartedAt, result.RequestWritten); err != nil {
					return err
				}
				return finish(txCtx, "unknown", first, result.ObservedAt)
			}); err != nil {
				s.log.Warn("settle unknown performance sample", "run_id", w.RunID, "error", err)
			}
			return
		}
		if !retry {
			return
		}
		timer := time.NewTimer(store.PerformanceRetryBackoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			save("cancelled", first)
			return
		case <-timer.C:
		}
	}
}
