//go:build darwin || linux

package gitsync

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"time"
)

func gitCommand(ctx context.Context, args []string) *exec.Cmd {
	limits := "ulimit -t 8 && ulimit -f 65536"
	if runtime.GOOS == "linux" {
		limits += " && ulimit -v 524288"
	}
	argv := append([]string{"-c", limits + " && exec git \"$@\"", "wrongendpoint-git"}, args...)
	cmd := exec.CommandContext(ctx, "/bin/sh", argv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	return cmd
}
