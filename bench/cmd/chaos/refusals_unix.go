//go:build unix

package main

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Each 503 gets its own observation against the allocated PostgreSQL endpoint.
// Pool exhaustion, slow probes, permission errors and HTTP status alone never
// establish a database outage. Only counts are retained.
type refusalObserver struct {
	config *pgx.ConnConfig
	probes chan struct{}
	kill   atomic.Int64
}

func databaseDown(err error) bool {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code == "57P01" || pg.Code == "57P02" || pg.Code == "57P03"
	}
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func (o *refusalObserver) probe(ctx context.Context) error {
	select {
	case o.probes <- struct{}{}:
		defer func() { <-o.probes }()
	default:
		return errors.New("witness connection budget exhausted")
	}
	conn, err := pgx.ConnectConfig(ctx, o.config)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	return conn.Ping(ctx)
}

func (o *refusalObserver) waitForRecovery(parent context.Context, epoch int64) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	defer o.kill.CompareAndSwap(epoch, 0)
	for ctx.Err() == nil {
		if o.probe(ctx) == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Launch alongside the offer so a connection restored between the failed
// admission and its HTTP response cannot erase the original observation.
func (o *refusalObserver) atOffer() <-chan bool {
	epoch := o.kill.Load()
	if epoch == 0 {
		return nil
	}
	result := make(chan bool, 1)
	go func() { result <- o.unavailable(epoch) }()
	return result
}

func (o *refusalObserver) unavailable(epoch int64) bool {
	if epoch == 0 || o.kill.Load() != epoch {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	return databaseDown(o.probe(ctx))
}

// Check at response time even if the offer probe is still in flight. A later
// crash cannot corroborate a refusal completed in a healthy epoch.
func (o *refusalObserver) observe(offer <-chan bool, replyEpoch int64) bool {
	select {
	case down := <-offer:
		return down || o.unavailable(replyEpoch)
	default:
		down := o.unavailable(replyEpoch)
		if offer != nil && <-offer {
			return true
		}
		return down
	}
}
