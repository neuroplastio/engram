//go:build unix

// Package follow keeps a host on an engram channel: it watches the head,
// installs each newer signed build into a home, restarts the program, checks
// that it came up, and goes back to the build before when it did not.
package follow

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"neuroplast.io/engram/sshsig"
)

// Config is one followed program, read from a file of "key = value" lines.
type Config struct {
	Path string // the file it was read from
	Name string // the file's name without .conf: the instance's name

	Base, Project, Channel string
	Keys                   []ed25519.PublicKey
	TokenFile              string // a private channel's token
	Artifact               string // the artifact, and the file name in bin/
	Home                   string

	Unit    string   // the systemd unit to restart and check
	Restart string   // a shell command instead of "systemctl restart Unit"
	Health  string   // a shell command that succeeds when the program is up
	Listen  []Socket // sockets the unit's main process must hold

	HealthTimeout, Settle   time.Duration
	Interval, Jitter, Delay time.Duration

	Require []string // paths that must exist before anything is installed
	Pause   string   // nothing is installed while this exists

	// Self marks the config that follows engram itself: no unit, and a new
	// build must pass "follow check" on every config before it is switched to.
	Self bool
}

// Socket is a port the program must be listening on.
type Socket struct {
	Proto string // tcp or udp
	Port  int
}

func (s Socket) String() string { return s.Proto + ":" + strconv.Itoa(s.Port) }

// Load reads a config file. An unknown key is an error: a misspelt require or
// delay must not read as absent.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c := &Config{
		Path: path, Name: strings.TrimSuffix(filepath.Base(path), ".conf"),
		HealthTimeout: 30 * time.Second, Settle: 5 * time.Second,
		Interval: 5 * time.Minute, Jitter: time.Minute,
	}
	var signers []string
	str := map[string]*string{
		"url": &c.Base, "project": &c.Project, "channel": &c.Channel, "token_file": &c.TokenFile,
		"artifact": &c.Artifact, "home": &c.Home, "unit": &c.Unit, "restart": &c.Restart,
		"health": &c.Health, "pause": &c.Pause,
	}
	dur := map[string]*time.Duration{
		"health_timeout": &c.HealthTimeout, "settle": &c.Settle,
		"interval": &c.Interval, "jitter": &c.Jitter, "delay": &c.Delay,
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		bad := func(format string, args ...any) (*Config, error) {
			return nil, fmt.Errorf("%s:%d: %s", path, n, fmt.Sprintf(format, args...))
		}
		key, value, ok := strings.Cut(line, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if !ok || value == "" {
			return bad("not key = value")
		}
		switch {
		case str[key] != nil:
			*str[key] = value
		case dur[key] != nil:
			d, err := time.ParseDuration(value)
			if err != nil || d < 0 {
				return bad("%s: %q is not a duration like 30s or 2h", key, value)
			}
			*dur[key] = d
		case key == "signer":
			signers = append(signers, value)
		case key == "require":
			c.Require = append(c.Require, value)
		case key == "listen":
			for _, v := range strings.Fields(value) {
				proto, port, _ := strings.Cut(v, ":")
				p, err := strconv.Atoi(port)
				if (proto != "tcp" && proto != "udp") || err != nil || p < 1 || p > 65535 {
					return bad("listen: %q is not tcp:PORT or udp:PORT", v)
				}
				c.Listen = append(c.Listen, Socket{proto, p})
			}
		case key == "self":
			if c.Self, err = strconv.ParseBool(value); err != nil {
				return bad("self: %q is not true or false", value)
			}
		default:
			return bad("unknown key %q", key)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	fail := func(msg string) (*Config, error) { return nil, fmt.Errorf("%s: %s", path, msg) }
	if c.Base == "" || c.Project == "" || c.Channel == "" {
		return fail("url, project and channel are required")
	}
	if c.Keys, err = sshsig.ParseAllowedSigners([]byte(strings.Join(signers, "\n"))); err != nil {
		return fail("signer: " + err.Error())
	}
	if len(c.Keys) == 0 {
		return fail("at least one signer is required")
	}
	if c.Artifact == "" {
		c.Artifact = c.Project
	}
	if c.Artifact != filepath.Base(c.Artifact) || strings.HasPrefix(c.Artifact, ".") {
		return fail("artifact is not a file name")
	}
	if c.Home == "" {
		c.Home = filepath.Join("/var/lib/engram", c.Name)
	}
	if !filepath.IsAbs(c.Home) {
		return fail("home must be an absolute path")
	}
	if c.Pause == "" {
		c.Pause = filepath.Join(c.Home, "pause")
	}
	if c.Interval < time.Second {
		return fail("interval is under a second")
	}
	switch {
	case c.Self && (c.Unit != "" || c.Restart != "" || c.Health != "" || len(c.Listen) > 0):
		return fail("self = true takes no unit, restart, health or listen")
	case len(c.Listen) > 0 && c.Unit == "":
		return fail("listen needs a unit")
	case !c.Self && c.Unit == "" && (c.Restart == "" || c.Health == ""):
		return fail("give a unit, or both restart and health")
	}
	return c, nil
}
