//go:build unix

package follow

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func shell(ctx context.Context, command string, env ...string) error {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	cmd.Env = append(os.Environ(), env...)
	// A command that leaves a daemon holding its output must not hang us.
	cmd.WaitDelay = 5 * time.Second
	return cmd.Run()
}

// restart asks for the program to be restarted and waits for that. How long it
// takes is the program's drain and the service manager's limit, not ours.
func (c *Config) restart(ctx context.Context) error {
	if c.Restart != "" {
		return shell(ctx, c.Restart)
	}
	out, err := exec.CommandContext(ctx, "systemctl", "restart", c.Unit).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl restart %s: %w: %s", c.Unit, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// probe checks once that the program is up, and says which process it is when
// that is known.
func (c *Config) probe(ctx context.Context) (pid int, err error) {
	if c.Unit != "" {
		out, err := exec.CommandContext(ctx, "systemctl", "show", "-p", "ActiveState", "-p", "MainPID", c.Unit).Output()
		if err != nil {
			return 0, fmt.Errorf("systemctl show %s: %w", c.Unit, err)
		}
		active := ""
		for _, line := range strings.Split(string(out), "\n") {
			switch k, v, _ := strings.Cut(line, "="); k {
			case "ActiveState":
				active = v
			case "MainPID":
				pid, _ = strconv.Atoi(v)
			}
		}
		if active != "active" {
			return 0, fmt.Errorf("%s is %s", c.Unit, active)
		}
	}
	if len(c.Listen) > 0 {
		if pid <= 0 {
			return 0, fmt.Errorf("%s has no main process", c.Unit)
		}
		if err := holds("/proc", pid, c.Listen); err != nil {
			return 0, err
		}
	}
	if c.Health != "" {
		if err := shell(ctx, c.Health, "MAINPID="+strconv.Itoa(pid)); err != nil {
			return 0, fmt.Errorf("health command: %w", err)
		}
	}
	return pid, nil
}

// up waits until the program is up, and still is, as the same process, Settle
// later: a build that listens and then dies is not up.
func (c *Config) up(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.HealthTimeout+c.Settle)
	defer cancel()
	deadline := time.Now().Add(c.HealthTimeout)
	var last error
	for {
		pid, err := c.probe(ctx)
		if err == nil {
			if !sleep(ctx, c.Settle) {
				return ctx.Err()
			}
			again, err := c.probe(ctx)
			switch {
			case err != nil:
				last = fmt.Errorf("came up, then: %w", err)
			case again != pid:
				last = errors.New("came up, then restarted")
			default:
				return nil
			}
		} else {
			last = err
		}
		if time.Now().After(deadline) || !sleep(ctx, time.Second) {
			return fmt.Errorf("not up within %s: %w", c.HealthTimeout, last)
		}
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// holds checks that a process has a socket listening on each port, from
// Linux's /proc: the process's descriptors, matched by inode against the
// socket tables of its network namespace.
func holds(proc string, pid int, want []Socket) error {
	dir := filepath.Join(proc, strconv.Itoa(pid))
	fds, err := os.ReadDir(filepath.Join(dir, "fd"))
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	mine := map[string]bool{}
	for _, e := range fds {
		target, err := os.Readlink(filepath.Join(dir, "fd", e.Name()))
		if inode, ok := strings.CutPrefix(target, "socket:["); err == nil && ok {
			mine[strings.TrimSuffix(inode, "]")] = true
		}
	}
	have := map[Socket]bool{}
	for _, table := range []string{"tcp", "tcp6", "udp", "udp6"} {
		f, err := os.Open(filepath.Join(dir, "net", table))
		if err != nil {
			continue // no IPv6, say
		}
		proto := strings.TrimSuffix(table, "6")
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			// sl local_address rem_address st … uid timeout inode
			col := strings.Fields(sc.Text())
			if len(col) < 10 || !mine[col[9]] || (proto == "tcp" && col[3] != "0A") {
				continue
			}
			_, hex, _ := strings.Cut(col[1], ":")
			if port, err := strconv.ParseUint(hex, 16, 16); err == nil {
				have[Socket{proto, int(port)}] = true
			}
		}
		f.Close()
	}
	for _, s := range want {
		if !have[s] {
			return fmt.Errorf("process %d does not hold %s", pid, s)
		}
	}
	return nil
}
