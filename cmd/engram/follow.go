//go:build unix

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"neuroplast.io/engram/follow"
)

const followUsage = `usage: engram follow <what> <config>
  run <config>            watch the channel and install what it publishes
  once <config>           look once, and exit
  check <config>          read the config and verify the channel; change nothing
  install <config>        copy the config to /etc/engram/follow and start its service
  rollback <config>       refuse the installed build and go back to the one before
  allow <config> <commit> try a refused build again`

func followCmd(ctx context.Context, args []string) error {
	if len(args) < 2 || (args[0] == "allow") != (len(args) == 3) || len(args) > 3 {
		return errors.New(followUsage)
	}
	// The program may run as a user of its own: whatever umask this was typed
	// under, it must be able to reach and run its build.
	syscall.Umask(0o022)
	// Under systemd the journal stamps each line itself.
	logf := func(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) }
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// The binary as it is now: argv[0] may be a link an update moves.
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if args[0] == "install" {
		return follow.Install(ctx, args[1], exe, logf)
	}
	path, err := filepath.Abs(args[1])
	if err != nil {
		return err
	}
	cfg, err := follow.Load(path)
	if err != nil {
		return err
	}
	f := &follow.Follower{Config: cfg, Log: logf}
	switch args[0] {
	case "run":
		var replaced func() bool
		if invoked := os.Args[0]; filepath.IsAbs(invoked) {
			replaced = func() bool {
				now, err := filepath.EvalSymlinks(invoked)
				return err == nil && now != exe
			}
		}
		return f.Run(ctx, replaced)
	case "once":
		return f.Once(ctx)
	case "check":
		return f.Check(ctx)
	case "rollback":
		return f.Rollback(ctx)
	case "allow":
		return f.Allow(args[2])
	}
	return errors.New(followUsage)
}
