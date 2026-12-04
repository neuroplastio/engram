//go:build unix

package follow

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"neuroplast.io/engram"
	"neuroplast.io/engram/sshsig"
	"neuroplast.io/engram/store"
)

type signing struct{ key ed25519.PrivateKey }

func (s signing) Public() ed25519.PublicKey { return s.key.Public().(ed25519.PublicKey) }
func (s signing) Sign(msg []byte) ([]byte, error) {
	return ed25519.Sign(s.key, msg), nil
}

type rig struct {
	t     *testing.T
	pub   *engram.Publisher
	conf  string
	home  string
	log   []string
	n     int
	extra string
}

// newRig is a channel behind a server, and a config whose "program" is a shell
// script: it is up when it exits 0.
func newRig(t *testing.T, extra string) *rig {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root, dir := t.TempDir(), t.TempDir()
	srv := httptest.NewServer(http.FileServer(http.Dir(root)))
	t.Cleanup(srv.Close)
	r := &rig{t: t, home: filepath.Join(dir, "home"), conf: filepath.Join(dir, "acme.conf")}
	r.pub = &engram.Publisher{Store: store.Dir(root), Signer: signing{key}, Project: "acme", Channel: "dev"}
	signer := strings.TrimSpace(sshsig.AllowedSigners("r@example.org", engram.Namespace, signing{key}.Public()))
	conf := fmt.Sprintf("url = %s\nproject = acme\nchannel = dev\nsigner = %s\nhome = %s\nhealth_timeout = 1s\nsettle = 0s\n", srv.URL, signer, r.home)
	if !strings.Contains(extra, "self") {
		conf += fmt.Sprintf("restart = true\nhealth = %s/bin/acme\n", r.home)
	}
	if err := os.WriteFile(r.conf, []byte(conf+extra), 0o644); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) publish(script string) string {
	r.n++
	commit := fmt.Sprintf("%040d", r.n)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := fmt.Sprintf("#!/bin/sh\n# %d\n%s\n", r.n, script)
	tw.WriteHeader(&tar.Header{Name: "acme", Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg})
	tw.Write([]byte(body))
	tw.Close()
	gz.Close()
	local := filepath.Join(r.t.TempDir(), "acme.tar.gz")
	if err := os.WriteFile(local, buf.Bytes(), 0o644); err != nil {
		r.t.Fatal(err)
	}
	_, err := r.pub.Publish(context.Background(), engram.Build{Commit: commit, Version: "v", Time: time.Now(), MinEnboot: 1},
		[]engram.Upload{{Name: "acme", OS: runtime.GOOS, Arch: runtime.GOARCH, Local: local}})
	if err != nil {
		r.t.Fatal(err)
	}
	return commit
}

func (r *rig) follower() *Follower {
	cfg, err := Load(r.conf)
	if err != nil {
		r.t.Fatal(err)
	}
	return &Follower{Config: cfg, Log: func(format string, a ...any) {
		r.log = append(r.log, fmt.Sprintf(format, a...))
	}}
}

// runs says which build bin points at.
func (r *rig) runs(commit string) {
	r.t.Helper()
	target, err := os.Readlink(filepath.Join(r.home, "bin"))
	if err != nil || filepath.Base(target) != commit {
		r.t.Fatalf("bin is %q (%v), want %s\n%s", target, err, commit, strings.Join(r.log, "\n"))
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestInstallRefuseRollBack(t *testing.T) {
	r := newRig(t, "")
	f, ctx := r.follower(), context.Background()

	one := r.publish("exit 0")
	must(t, f.Once(ctx))
	r.runs(one)
	must(t, f.Once(ctx)) // nothing newer; the server's 304 keeps the head
	r.runs(one)

	bad := r.publish("exit 1")
	if err := f.Once(ctx); err == nil {
		t.Fatal("a build that does not come up is an error")
	}
	r.runs(one)
	// Not tried again, by this follower or a new one.
	must(t, f.Once(ctx))
	must(t, r.follower().Once(ctx))
	r.runs(one)

	three := r.publish("exit 0")
	must(t, f.Once(ctx))
	r.runs(three)
	if _, err := os.Stat(filepath.Join(r.home, "builds", bad)); err == nil {
		t.Fatal("the refused build was kept")
	}

	must(t, f.Rollback(ctx))
	r.runs(one)
	must(t, r.follower().Once(ctx))
	r.runs(one)
	must(t, f.Allow(three))
	must(t, r.follower().Once(ctx))
	r.runs(three)
}

func TestResumesPending(t *testing.T) {
	r := newRig(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	one := r.publish("exit 0")
	f := r.follower()
	must(t, f.Once(ctx))
	two := r.publish("exit 0")
	f.Config.Restart = "sleep 30"
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	if err := f.Once(ctx); err == nil {
		t.Fatal("stopped mid-restart")
	}
	s, err := readState(r.home)
	must(t, err)
	if s.Pending.Commit != two || s.Current.Commit != one || len(s.Refused) != 0 {
		t.Fatalf("state %+v", s)
	}
	must(t, r.follower().Once(context.Background()))
	s, err = readState(r.home)
	must(t, err)
	if s.Pending.Commit != "" || s.Current.Commit != two || s.Previous.Commit != one {
		t.Fatalf("state %+v", s)
	}
}

func TestRequirePauseDelay(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "secret")
	r := newRig(t, "require = "+gate+"\ndelay = 1h\n")
	ctx := context.Background()
	one := r.publish("exit 0")
	f := r.follower()
	now := time.Now()
	f.now = func() time.Time { return now }
	nothing := func() {
		t.Helper()
		must(t, f.Once(ctx))
		if _, err := os.Lstat(filepath.Join(r.home, "bin")); err == nil {
			t.Fatal("installed too soon")
		}
	}
	nothing()
	must(t, os.WriteFile(gate, nil, 0o600))
	nothing() // first seen now
	must(t, os.WriteFile(f.Config.Pause, nil, 0o600))
	now = now.Add(40 * time.Minute)
	nothing()
	must(t, os.Remove(f.Config.Pause))
	r.publish("exit 0")
	nothing()
	// The first is old enough and the second is not.
	now = now.Add(30 * time.Minute)
	must(t, f.Once(ctx))
	r.runs(one)
}

// A self-follower switches only to a build whose own check passes.
func TestSelfPreflight(t *testing.T) {
	r := newRig(t, "self = true\n")
	ctx := context.Background()
	one := r.publish(`[ "$1 $2" = "follow check" ]`)
	f := r.follower()
	must(t, f.Once(ctx))
	r.runs(one)
	r.publish("exit 1")
	if err := f.Once(ctx); err == nil {
		t.Fatal("a failed check is an error")
	}
	r.runs(one)
	must(t, f.Check(ctx))
}

func TestConfigRefusesTypos(t *testing.T) {
	r := newRig(t, "requires = /x\n")
	if _, err := Load(r.conf); err == nil || !strings.Contains(err.Error(), `unknown key "requires"`) {
		t.Fatal(err)
	}
}

func TestHolds(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer tcp.Close()
	udp, err := net.ListenPacket("udp", ":0")
	must(t, err)
	defer udp.Close()
	want := []Socket{{"tcp", tcp.Addr().(*net.TCPAddr).Port}, {"udp", udp.LocalAddr().(*net.UDPAddr).Port}}
	must(t, holds("/proc", os.Getpid(), want))
	tcp.Close()
	if holds("/proc", os.Getpid(), want) == nil {
		t.Fatal("a closed socket is not held")
	}
}

// A unit that already runs the build being switched to is not restarted.
func TestRunning(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	home, bin := t.TempDir(), t.TempDir()
	build := filepath.Join(home, "builds", "abc")
	must(t, os.MkdirAll(build, 0o755))
	sleeper, err := os.ReadFile("/bin/sleep")
	must(t, err)
	must(t, os.WriteFile(filepath.Join(build, "sleep"), sleeper, 0o755))
	// Started through a link, as a unit starts <home>/bin/<name>.
	must(t, os.Symlink(filepath.Join("builds", "abc"), filepath.Join(home, "bin")))
	cmd := exec.Command(filepath.Join(home, "bin", "sleep"), "30")
	must(t, cmd.Start())
	defer func() { cmd.Process.Kill(); cmd.Wait() }()

	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	c := &Config{Home: home, Unit: "acme.service"}
	for _, tc := range []struct {
		active, commit string
		pid            int
		want           bool
	}{
		{"active", "abc", cmd.Process.Pid, true},
		{"deactivating", "abc", cmd.Process.Pid, false},
		{"active", "other", cmd.Process.Pid, false},
		{"active", "abc", os.Getpid(), false},
		{"inactive", "abc", 0, false},
	} {
		fake := fmt.Sprintf("#!/bin/sh\necho ActiveState=%s\necho MainPID=%d\n", tc.active, tc.pid)
		must(t, os.WriteFile(filepath.Join(bin, "systemctl"), []byte(fake), 0o755))
		if got := c.running(context.Background(), tc.commit); got != tc.want {
			t.Errorf("%+v: got %v", tc, got)
		}
	}
}
