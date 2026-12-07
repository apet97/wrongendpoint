//go:build unix

package recovery

import (
	"os"
	"runtime"
	"syscall"
)

type ProcessCost struct {
	Exits       int     `json:"exits_observed"`
	CPUSecs     float64 `json:"cpu_seconds"`
	MaxRSSBytes int64   `json:"max_single_process_rss_bytes"`
}

// Include every reaped incarnation, including processes killed during faults.
func (c *ProcessCost) Add(state *os.ProcessState) {
	if state == nil {
		return
	}
	c.Exits++
	c.CPUSecs += (state.SystemTime() + state.UserTime()).Seconds()
	if u, ok := state.SysUsage().(*syscall.Rusage); ok {
		rss := int64(u.Maxrss)
		if runtime.GOOS != "darwin" {
			rss *= 1024
		}
		c.MaxRSSBytes = max(c.MaxRSSBytes, rss)
	}
}
