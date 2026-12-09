package httpapi

import (
	"context"
	"time"

	"github.com/apet97/wrongendpoint/internal/live"
)

func waitFor[T any](ctx context.Context, s *Server, ws string, filter live.Filter, seconds int, read func() (T, bool, error)) (T, error) {
	var sub *live.Subscriber
	if seconds > 0 {
		sub = s.hub.Subscribe(ws, filter)
		defer s.hub.Unsubscribe(sub)
	}
	end := time.Now().Add(time.Duration(seconds) * time.Second)
	for {
		v, ready, err := read()
		if err != nil || ready || seconds == 0 || !time.Now().Before(end) {
			if recheck, ok := ctx.Value(recheckKey).(func(context.Context) error); ok && err == nil {
				if err := recheck(ctx); err != nil {
					var empty T
					return empty, err
				}
			}
			return v, err
		}
		timer := time.NewTimer(min(time.Second, time.Until(end)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return v, ctx.Err()
		case <-sub.C:
			timer.Stop()
		case <-timer.C:
		}
	}
}
