package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/apet97/wrongendpoint/internal/db"
)

func (a *App) startWorkerHealth(ctx context.Context) (net.Listener, error) {
	path := a.Config.WorkerHealthSocket
	if a.Config.Role != "worker" || a.Engine == nil || !filepath.IsAbs(path) {
		return nil, errors.New("worker health requires a detached worker and an absolute socket path")
	}
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil || !dir.IsDir() || dir.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("worker health socket requires a private directory")
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("worker health socket: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			reply := byte(0)
			if ctx.Err() == nil && a.Engine.Healthy() {
				probe, cancel := context.WithTimeout(ctx, time.Second)
				var allowed bool
				err := a.Pool.QueryRow(probe, `SELECT current_setting('transaction_read_only')='off'
					AND has_table_privilege('deliveries','SELECT')
					AND has_table_privilege('deliveries','UPDATE')
					AND has_table_privilege('delivery_attempts','INSERT')
					AND has_table_privilege('delivery_attempts','UPDATE')
					AND NOT EXISTS(SELECT 1 FROM deliveries LIMIT 0)`).Scan(&allowed)
				if err == nil && allowed {
					if _, err := db.ExecutionAccess(probe, a.Pool, a.Config.CutoverGeneration); err == nil {
						reply = 1
					}
				}
				cancel()
			}
			_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
			_, _ = conn.Write([]byte{reply})
			_ = conn.Close()
		}
	}()
	return ln, nil
}
