//go:build unix

package follow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Where an installed follower lives.
const (
	ConfigDir = "/etc/engram/follow"
	unitFile  = "/etc/systemd/system/engram-follow@.service"
)

// Unit is the systemd template unit, running the engram at exe. Its instance
// name is a config's. Restart=always is how a follower picks up a new engram:
// it exits, and is started again.
func Unit(exe string) string {
	return `# Written by "engram follow install".
[Unit]
Description=Keep %i on its engram channel
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
ExecStart=` + exe + ` follow run ` + ConfigDir + `/%i.conf
Restart=always
RestartSec=30

[Install]
WantedBy=multi-user.target
`
}

// Install copies a config into ConfigDir, writes the template unit and starts
// the instance. The unit runs the self-followed engram once a config marked
// self has installed one, and exe until then.
func Install(ctx context.Context, src, exe string, logf func(string, ...any)) error {
	cfg, err := Load(src)
	if err != nil {
		return err
	}
	if strings.ContainsAny(cfg.Name, " /@\\") {
		return fmt.Errorf("%q cannot name a unit instance", cfg.Name)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(ConfigDir, 0o755); err != nil {
		return err
	}
	dst := filepath.Join(ConfigDir, cfg.Name+".conf")
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		return err
	}
	// A self-followed engram is fetched now, so that the unit can run it.
	if cfg.Self {
		if cfg, err = Load(dst); err != nil {
			return err
		}
		if err := (&Follower{Config: cfg, Log: logf}).Once(ctx); err != nil {
			return err
		}
	}
	confs, err := filepath.Glob(filepath.Join(ConfigDir, "*.conf"))
	if err != nil {
		return err
	}
	for _, p := range confs {
		other, err := Load(p)
		if err != nil || !other.Self {
			continue
		}
		own := filepath.Join(other.Home, "bin", other.Artifact)
		if _, err := os.Stat(own); err == nil {
			exe = own
		}
	}
	if strings.ContainsAny(exe, " \t\n%\"'\\") {
		return errors.New("engram's path cannot go in a unit: " + exe)
	}
	if err := os.WriteFile(unitFile, []byte(Unit(exe)), 0o644); err != nil {
		return err
	}
	instance := "engram-follow@" + cfg.Name + ".service"
	for _, args := range [][]string{{"daemon-reload"}, {"enable", instance}, {"restart", instance},
		// The others may be running another engram: they pick up where they
		// were, a half-done install included.
		{"try-restart", "engram-follow@*.service"}} {
		if out, err := exec.Command("systemctl", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
	}
	logf("installed %s and started %s, running %s", dst, instance, exe)
	return nil
}
