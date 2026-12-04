//go:build unix

package follow

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ref is one build: its signed sequence and its commit.
type ref struct {
	Seq    int
	Commit string
}

// state is what a follower remembers, in <home>/state:
//
//	current <seq> <commit>              the build that came up
//	previous <seq> <commit>             the one before it, to go back to
//	pending <seq> <commit>              switched to, not yet known to be up
//	refused <commit>                    never to be tried again
//	seen <seq> <commit> <unix seconds>  waiting out the delay
//	accepted <seq>                      the highest sequence installed
type state struct {
	Current, Previous, Pending ref
	Accepted                   int
	Refused                    []string
	Seen                       []seen
}

type seen struct {
	ref
	At time.Time
}

func (s *state) refused(commit string) bool {
	for _, c := range s.Refused {
		if c == commit {
			return true
		}
	}
	return false
}

func readState(home string) (*state, error) {
	s := &state{}
	data, err := os.ReadFile(filepath.Join(home, "state"))
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		num := func(i int) int64 {
			if i >= len(f) {
				err = errors.New("short line")
				return 0
			}
			n, e := strconv.ParseInt(f[i], 10, 64)
			if e != nil {
				err = e
			}
			return n
		}
		switch {
		case f[0] == "current" && len(f) == 3:
			s.Current = ref{int(num(1)), f[2]}
		case f[0] == "previous" && len(f) == 3:
			s.Previous = ref{int(num(1)), f[2]}
		case f[0] == "pending" && len(f) == 3:
			s.Pending = ref{int(num(1)), f[2]}
		case f[0] == "refused" && len(f) == 2:
			s.Refused = append(s.Refused, f[1])
		case f[0] == "seen" && len(f) == 4:
			s.Seen = append(s.Seen, seen{ref{int(num(1)), f[2]}, time.Unix(num(3), 0)})
		case f[0] == "accepted":
			s.Accepted = int(num(1))
		default:
			err = errors.New("unknown line")
		}
		// A state that cannot be read must not read as a fresh host's: that
		// would install anything, refused builds included.
		if err != nil {
			return nil, errors.New("follow: " + filepath.Join(home, "state") + ": bad line: " + line)
		}
	}
	return s, nil
}

func (s *state) write(home string) error {
	var b strings.Builder
	line := func(f ...string) { b.WriteString(strings.Join(f, " ") + "\n") }
	for _, r := range []struct {
		name string
		ref
	}{{"current", s.Current}, {"previous", s.Previous}, {"pending", s.Pending}} {
		if r.Commit != "" {
			line(r.name, strconv.Itoa(r.Seq), r.Commit)
		}
	}
	line("accepted", strconv.Itoa(s.Accepted))
	for _, c := range s.Refused {
		line("refused", c)
	}
	for _, v := range s.Seen {
		line("seen", strconv.Itoa(v.Seq), v.Commit, strconv.FormatInt(v.At.Unix(), 10))
	}
	tmp := filepath.Join(home, ".state-new")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(b.String())
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(home, "state"))
}

// lock holds the home, so that the service and a command typed by hand never
// change it at once.
func lock(home string) (func(), error) {
	// Readable by all: the program may run as a user of its own.
	if err := os.MkdirAll(filepath.Join(home, "builds"), 0o755); err != nil {
		return nil, err
	}
	f, err := os.Open(home)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}
