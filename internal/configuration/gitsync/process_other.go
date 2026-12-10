//go:build !darwin && !linux

package gitsync

import (
	"context"
	"os/exec"
)

func gitCommand(ctx context.Context, args []string) *exec.Cmd {
	return exec.CommandContext(ctx, "git", args...)
}
