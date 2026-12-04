//go:build unix

package follow

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"neuroplast.io/engram"
)

// maxBinary bounds what an archive may unpack to.
const maxBinary = 1 << 30

// maxSeen bounds the builds waiting out a delay.
const maxSeen = 256

// Follower follows one config. It is not for concurrent use.
type Follower struct {
	Config *Config
	// Log gets one line per decision.
	Log func(format string, args ...any)

	// What the head said last, for a server that answers "not modified".
	tag  string
	head *engram.Head
	said map[string]bool // reasons for doing nothing already logged

	now func() time.Time // for tests
}

func (f *Follower) log(format string, args ...any) {
	f.said = nil
	f.Log(format, args...)
}

// skip logs why nothing is being done, once until something else happens.
func (f *Follower) skip(format string, args ...any) {
	if s := fmt.Sprintf(format, args...); !f.said[s] {
		if f.said == nil {
			f.said = map[string]bool{}
		}
		f.said[s] = true
		f.Log("skip: %s", s)
	}
}

func (f *Follower) time() time.Time {
	if f.now != nil {
		return f.now()
	}
	return time.Now()
}

func (f *Follower) client() (*engram.Client, error) {
	c := f.Config
	client := &engram.Client{Base: c.Base, Project: c.Project, Channel: c.Channel, Keys: c.Keys}
	if c.TokenFile != "" {
		b, err := os.ReadFile(c.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("token_file: %w", err)
		}
		client.Token = strings.TrimSpace(string(b))
	}
	return client, nil
}

// Run polls until ctx is done, or until replaced says this program's own
// binary is no longer the one installed: it then returns nil, for the service
// manager to start the new one.
func (f *Follower) Run(ctx context.Context, replaced func() bool) error {
	for {
		if err := f.Once(ctx); err != nil && ctx.Err() == nil {
			f.skip("error: %v", err)
		}
		if replaced != nil && replaced() {
			f.log("engram was updated: exiting to be started again")
			return nil
		}
		d := f.Config.Interval
		if f.Config.Jitter > 0 {
			d += rand.N(f.Config.Jitter)
		}
		if !sleep(ctx, d) {
			return nil
		}
	}
}

// Once looks at the channel and does what it finds to do. A build that did not
// come up is an error, after the build before it is back.
func (f *Follower) Once(ctx context.Context) error {
	c := f.Config
	unlock, err := lock(c.Home)
	if err != nil {
		return err
	}
	defer unlock()
	s, err := readState(c.Home)
	if err != nil {
		return err
	}
	// An apply that was cut short, by a reboot or by this service stopping:
	// finish it before looking for anything newer.
	if s.Pending.Commit != "" {
		f.log("resuming: seq %d (%s) was switched to and not checked", s.Pending.Seq, s.Pending.Commit)
		return f.apply(ctx, s)
	}
	if _, err := os.Stat(c.Pause); err == nil {
		f.skip("paused by %s", c.Pause)
		return nil
	}
	for _, p := range c.Require {
		if _, err := os.Stat(p); err != nil {
			f.skip("waiting for %s", p)
			return nil
		}
	}

	client, err := f.client()
	if err != nil {
		return err
	}
	head, tag, err := client.HeadIfChanged(ctx, f.tag)
	if err != nil {
		return fmt.Errorf("head: %w", err)
	}
	if head != nil {
		f.head, f.tag = head, tag
	}
	m, err := f.choose(ctx, client, s)
	if err != nil || m == nil {
		return err
	}
	if err := f.stage(ctx, client, m); err != nil {
		return err
	}
	next := ref{m.Build.Seq, m.Build.Commit}
	if c.Self {
		if err := f.preflight(ctx, next); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.Refused = append(s.Refused, next.Commit)
			if e := s.write(c.Home); e != nil {
				return e
			}
			f.log("refused: seq %d (%s) failed its check, still on seq %d: %v", next.Seq, next.Commit, s.Current.Seq, err)
			return err
		}
	}
	f.log("installing: seq %d (%s) %s, after seq %d", next.Seq, next.Commit, m.Build.Version, s.Current.Seq)
	s.Pending = next
	if err := s.write(c.Home); err != nil {
		return err
	}
	return f.apply(ctx, s)
}

// choose picks the build to install now, or none. The head is unsigned: it
// only says where to look, and every sequence compared is a manifest's own.
func (f *Follower) choose(ctx context.Context, client *engram.Client, s *state) (*engram.Manifest, error) {
	c := f.Config
	now := f.time()
	changed := false
	if h := f.head; h != nil && h.Build != nil {
		b := *h.Build
		known := slices.ContainsFunc(s.Seen, func(v seen) bool { return v.Commit == b.Commit })
		switch {
		case b.Commit == s.Current.Commit:
		case s.refused(b.Commit):
			f.skip("%s is refused: it did not come up here", b.Commit)
		case b.Seq <= s.Accepted:
		case !known:
			s.Seen = append(s.Seen, seen{ref{b.Seq, b.Commit}, now})
			if len(s.Seen) > maxSeen {
				s.Seen = s.Seen[len(s.Seen)-maxSeen:]
			}
			changed = true
		}
	}
	// Newest first among those old enough, so that a channel that publishes
	// more often than the delay still moves.
	slices.SortStableFunc(s.Seen, func(a, b seen) int { return a.Seq - b.Seq })
	var chosen *engram.Manifest
	for i := len(s.Seen) - 1; i >= 0 && chosen == nil; i-- {
		v := s.Seen[i]
		if wait := c.Delay - now.Sub(v.At); wait > 0 {
			f.skip("seq %d (%s) is due %s", v.Seq, v.Commit, v.At.Add(c.Delay).UTC().Format(time.RFC3339))
			continue
		}
		m, err := client.Manifest(ctx, v.Commit)
		switch {
		case errors.Is(err, engram.ErrNotLive):
			f.skip("%s is no longer on the channel", v.Commit)
		case err != nil:
			if changed {
				if e := s.write(c.Home); e != nil {
					return nil, e
				}
			}
			return nil, err
		case m.Build.Seq <= s.Accepted:
			f.skip("%s: its signed seq %d is not after %d", v.Commit, m.Build.Seq, s.Accepted)
		default:
			chosen = m
			continue
		}
		s.Seen = slices.Delete(s.Seen, i, i+1)
		changed = true
	}
	if changed {
		if err := s.write(c.Home); err != nil {
			return nil, err
		}
	}
	return chosen, nil
}

// stage downloads a build and puts it in builds/<commit>/.
func (f *Follower) stage(ctx context.Context, client *engram.Client, m *engram.Manifest) error {
	c := f.Config
	a, ok := m.Find(c.Artifact, runtime.GOOS, runtime.GOARCH)
	if !ok {
		return fmt.Errorf("%s has no %s for %s/%s", m.Build.Commit, c.Artifact, runtime.GOOS, runtime.GOARCH)
	}
	data, err := client.Download(ctx, m, a)
	if err != nil {
		return err
	}
	if strings.HasSuffix(a.Path, ".tar.gz") || strings.HasSuffix(a.Path, ".tgz") {
		if data, err = unpack(data, c.Artifact); err != nil {
			return fmt.Errorf("%s: %w", a.Path, err)
		}
	}
	builds := filepath.Join(c.Home, "builds")
	tmp, err := os.MkdirTemp(builds, ".new-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(tmp, c.Artifact), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err == nil {
		err = file.Chmod(0o755) // whatever the umask
	}
	if err == nil {
		err = file.Sync()
	}
	if e := file.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	dir := filepath.Join(builds, m.Build.Commit)
	if err := os.RemoveAll(dir); err != nil { // what an interrupted install left
		return err
	}
	return os.Rename(tmp, dir)
}

func unpack(data []byte, name string) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("no file %q in the archive", name)
		}
		if err != nil {
			return nil, err
		}
		if strings.TrimPrefix(h.Name, "./") != name || h.Typeflag != tar.TypeReg {
			continue
		}
		if h.Size > maxBinary {
			return nil, fmt.Errorf("%q is larger than %d bytes", name, maxBinary)
		}
		return io.ReadAll(tr)
	}
}

// preflight runs a new engram's own check on every config beside this one,
// before anything points at it.
func (f *Follower) preflight(ctx context.Context, next ref) error {
	bin := filepath.Join(f.Config.Home, "builds", next.Commit, f.Config.Artifact)
	confs, err := filepath.Glob(filepath.Join(filepath.Dir(f.Config.Path), "*.conf"))
	if err != nil {
		return err
	}
	if !slices.Contains(confs, f.Config.Path) {
		confs = append(confs, f.Config.Path)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	for _, conf := range confs {
		out, err := exec.CommandContext(ctx, bin, "follow", "check", conf).CombinedOutput()
		if err != nil {
			return fmt.Errorf("follow check %s: %w: %s", conf, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// Check is what a new engram must be able to do before it takes over: read the
// config, read its state, and verify what the channel holds.
func (f *Follower) Check(ctx context.Context) error {
	if _, err := readState(f.Config.Home); err != nil {
		return err
	}
	client, err := f.client()
	if err != nil {
		return err
	}
	_, err = client.Latest(ctx, 0)
	return err
}

// apply switches to the pending build, restarts the program and checks it. A
// build that does not come up is refused and the one before it put back.
func (f *Follower) apply(ctx context.Context, s *state) error {
	c := f.Config
	next := s.Pending
	if err := link(c.Home, next.Commit); err != nil {
		return err
	}
	var failed error
	if !c.Self {
		if c.running(ctx, next.Commit) {
			f.log("not restarting: %s already runs seq %d", c.Unit, next.Seq)
		} else if err := c.restart(ctx); err != nil {
			f.log("restart: %v", err) // the health check decides
		}
		failed = c.up(ctx)
	}
	// Stopped while waiting says nothing about the build: it stays pending.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.Pending = ref{}
	s.Seen = slices.DeleteFunc(s.Seen, func(v seen) bool { return v.Seq <= next.Seq })
	if failed == nil {
		if s.Current.Commit != next.Commit {
			s.Previous, s.Current = s.Current, next
		}
		s.Accepted = max(s.Accepted, next.Seq)
		if err := s.write(c.Home); err != nil {
			return err
		}
		prune(c.Home, s.Current.Commit, s.Previous.Commit)
		f.log("up: seq %d (%s)", next.Seq, next.Commit)
		return nil
	}
	if !s.refused(next.Commit) {
		s.Refused = append(s.Refused, next.Commit)
	}
	if err := s.write(c.Home); err != nil {
		return err
	}
	f.log("refused: seq %d (%s) did not come up, and is not tried again: %v", next.Seq, next.Commit, failed)
	if s.Current.Commit == "" || s.Current.Commit == next.Commit {
		f.log("no earlier build to go back to")
		return failed
	}
	if err := f.back(ctx, s.Current); err != nil {
		return err
	}
	return failed
}

// back puts an installed build back and restarts the program.
func (f *Follower) back(ctx context.Context, to ref) error {
	c := f.Config
	if err := link(c.Home, to.Commit); err != nil {
		return err
	}
	if !c.Self {
		if err := c.restart(ctx); err != nil {
			f.log("restart: %v", err)
		}
		if err := c.up(ctx); err != nil {
			f.log("rolled back to seq %d (%s), which is NOT up: %v", to.Seq, to.Commit, err)
			return err
		}
	}
	f.log("rolled back: seq %d (%s) is up", to.Seq, to.Commit)
	return nil
}

// Rollback refuses the installed build and goes back to the one before. The
// accepted sequence stays, so only a newer build is installed after it.
func (f *Follower) Rollback(ctx context.Context) error {
	unlock, err := lock(f.Config.Home)
	if err != nil {
		return err
	}
	defer unlock()
	s, err := readState(f.Config.Home)
	if err != nil {
		return err
	}
	bad, to := s.Current, s.Previous
	if s.Pending.Commit != "" {
		bad, to = s.Pending, s.Current
	}
	if to.Commit == "" {
		return errors.New("there is no earlier build to go back to")
	}
	if _, err := os.Stat(filepath.Join(f.Config.Home, "builds", to.Commit, f.Config.Artifact)); err != nil {
		return fmt.Errorf("the earlier build is gone: %w", err)
	}
	if !s.refused(bad.Commit) {
		s.Refused = append(s.Refused, bad.Commit)
	}
	s.Current, s.Previous, s.Pending = to, ref{}, ref{}
	if err := s.write(f.Config.Home); err != nil {
		return err
	}
	f.log("refused: seq %d (%s), by hand", bad.Seq, bad.Commit)
	return f.back(ctx, to)
}

// Allow takes a commit off the refused list, for a build that failed for a
// reason that was not its own. It is installed if the channel's head still
// names it and it is newer than the installed one.
func (f *Follower) Allow(commit string) error {
	unlock, err := lock(f.Config.Home)
	if err != nil {
		return err
	}
	defer unlock()
	s, err := readState(f.Config.Home)
	if err != nil {
		return err
	}
	if !s.refused(commit) {
		return fmt.Errorf("%s is not refused", commit)
	}
	s.Refused = slices.DeleteFunc(s.Refused, func(c string) bool { return c == commit })
	// After a rollback by hand the commit's sequence counts as accepted.
	s.Accepted = s.Current.Seq
	if err := s.write(f.Config.Home); err != nil {
		return err
	}
	f.log("allowed: %s", commit)
	return nil
}

// link points bin at a build, atomically.
func link(home, commit string) error {
	tmp := filepath.Join(home, ".bin-new")
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Symlink(filepath.Join("builds", commit), tmp); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(home, "bin"))
}

// prune keeps the builds named and removes the rest.
func prune(home string, keep ...string) {
	builds := filepath.Join(home, "builds")
	entries, err := os.ReadDir(builds)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !slices.Contains(keep, e.Name()) {
			os.RemoveAll(filepath.Join(builds, e.Name()))
		}
	}
}
