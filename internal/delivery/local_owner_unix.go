//go:build unix

package delivery

import (
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

const (
	keyName      = "session.key"
	maxLoginSize = 512 << 10 // includes both logins and the encryption overhead
)

// Keep identities, not an open descriptor or a second copy of the key.
type localDirectory struct {
	path, login    string
	dir, key, last os.FileInfo
	tokenFile      os.FileInfo
}

func loginFiles(files state.Files) loginStorage {
	if files.Dir == "" {
		return nil
	}
	return &localDirectory{path: filepath.Clean(files.Dir), login: filepath.Base(files.SessionPath())}
}

// The directory survives a login rename and key removal. A separate open
// per operation also excludes other owners in this process. Close releases
// the lock even after a crash, without a lock file to clean up.
func (s *localDirectory) lock(create bool) (io.Closer, error) {
	dir, err := s.open(create, false)
	if err != nil {
		return nil, err
	}
	if unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		dir.Close()
		return nil, errLocal
	}
	return dir, nil
}

func privateFile(dir *os.File, name string) (*os.File, os.FileInfo, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	info, err := f.Stat()
	if err == nil && info.Mode() == 0o600 {
		st := info.Sys().(*syscall.Stat_t)
		if int(st.Uid) == os.Geteuid() && st.Nlink == 1 {
			return f, info, nil
		}
	}
	f.Close()
	return nil, nil, errLocal
}

func (s *localDirectory) localKey(create bool) ([]byte, error) {
	dir, err := s.open(create, false)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	var st unix.Stat_t
	err = unix.Fstatat(int(dir.Fd()), s.login, &st, unix.AT_SYMLINK_NOFOLLOW)
	if !create && err == unix.ENOENT {
		return nil, ErrQRRequired
	}
	if create && err != unix.ENOENT || !create && err != nil {
		return nil, errLocal
	}
	key := make([]byte, localKeySize)
	f, info, err := privateFile(dir, keyName)
	if err == unix.ENOENT {
		if !create {
			return nil, ErrQRRequired
		}
		if _, err := rand.Read(key); err != nil || publishAt(dir, keyName, key, true) != nil {
			clear(key)
			return nil, errLocal
		}
		f, info, err = privateFile(dir, keyName)
	}
	if err != nil {
		clear(key)
		return nil, errLocal
	}
	defer f.Close()
	if _, err := io.ReadFull(f, key); err != nil || info.Size() != localKeySize {
		clear(key)
		return nil, errLocal
	}
	s.key = info
	return key, nil
}

func unchanged(dir *os.File, name string, previous os.FileInfo) bool {
	f, info, err := privateFile(dir, name)
	if err != nil {
		return false
	}
	f.Close()
	return previous != nil && os.SameFile(info, previous) && info.Size() == previous.Size() && info.ModTime().Equal(previous.ModTime())
}

// Parents can include system aliases such as /var on macOS. Never follow
// a link for the agent directory itself or either file inside it.
func (s *localDirectory) open(create, checkLogin bool) (*os.File, error) {
	if create && s.dir == nil {
		if err := os.MkdirAll(s.path, 0o700); err != nil {
			return nil, errLocal
		}
	}
	dir, err := os.OpenFile(s.path, unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) && !create {
		return nil, ErrQRRequired
	}
	if err != nil {
		return nil, errLocal
	}
	info, err := dir.Stat()
	if err != nil || info.Mode() != os.ModeDir|0o700 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		dir.Close()
		return nil, errLocal
	}
	if s.dir != nil && !os.SameFile(s.dir, info) || s.key != nil && !unchanged(dir, keyName, s.key) ||
		checkLogin && !unchanged(dir, s.login, s.last) {
		dir.Close()
		return nil, ErrStale
	}
	s.dir = info
	return dir, nil
}

func (s *localDirectory) read() ([]byte, error) {
	dir, err := s.open(false, false)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	f, info, err := privateFile(dir, s.login)
	if err != nil {
		return nil, errLocal
	}
	defer f.Close()
	if info.Size() > maxLoginSize {
		return nil, errLocal
	}
	data, err := io.ReadAll(io.LimitReader(f, maxLoginSize+1))
	if err != nil || len(data) > maxLoginSize {
		return nil, errLocal
	}
	s.last = info
	return data, nil
}

func (s *localDirectory) publish(sealed []byte, create bool) error {
	if len(sealed) > maxLoginSize {
		return errLocal
	}
	dir, err := s.open(create, !create)
	if err != nil {
		return err
	}
	defer dir.Close()
	return publishAt(dir, s.login, sealed, create)
}

func (s *localDirectory) publishToken(token string) error {
	dir, err := s.open(false, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	return publishAt(dir, "agent-token", []byte(token+"\n"), true)
}

// The connection token has its own identity and permissions. Never follow
// a link, wait on a FIFO or accept a replacement with identical contents.
func (s *localDirectory) token() (string, error) {
	dir, err := s.open(false, false)
	if errors.Is(err, ErrQRRequired) {
		return "", os.ErrNotExist
	}
	if err != nil {
		return "", err
	}
	defer dir.Close()
	f, info, err := privateFile(dir, "agent-token")
	if err != nil {
		return "", err
	}
	defer f.Close()
	const limit = 4096
	if info.Size() > limit || s.tokenFile != nil && !os.SameFile(info, s.tokenFile) {
		return "", ErrStale
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	defer clear(data)
	if err != nil || len(data) > limit {
		return "", errLocal
	}
	token := strings.TrimSuffix(string(data), "\n")
	if len(token) <= 4 || !strings.HasPrefix(token, "iwc_") || strings.ContainsAny(token, " \r\n\t") {
		return "", errLocal
	}
	s.tokenFile = info
	return token, nil
}

func (s *localDirectory) removeToken() error {
	dir, err := s.open(false, false)
	if err != nil {
		return err
	}
	defer dir.Close()
	if !unchanged(dir, "agent-token", s.tokenFile) {
		return ErrStale
	}
	if unix.Unlinkat(int(dir.Fd()), "agent-token", 0) != nil || dir.Sync() != nil {
		return errLocal
	}
	return nil
}

// As in state.WriteAtomic, but keep every operation relative to the same
// private directory. First installs link rather than replace any existing file.
func publishAt(dir *os.File, name string, data []byte, create bool) error {
	d := int(dir.Fd())
	temp := ".tmp-" + rand.Text()
	fd, err := unix.Openat(d, temp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return errLocal
	}
	defer func() {
		if temp != "" {
			_ = unix.Unlinkat(d, temp, 0)
		}
	}()
	f := os.NewFile(uintptr(fd), temp)
	_, err = f.Write(data)
	if err != nil || f.Sync() != nil {
		f.Close()
		return errLocal
	}
	if f.Close() != nil {
		return errLocal
	}
	if create {
		if unix.Linkat(d, temp, d, name, 0) != nil || unix.Unlinkat(d, temp, 0) != nil {
			return errLocal
		}
	} else if unix.Renameat(d, temp, d, name) != nil {
		return errLocal
	}
	temp = ""
	if dir.Sync() != nil {
		return errLocal
	}
	return nil
}

func (s *localDirectory) wipe() error {
	if s.key == nil {
		return errLocal
	}
	dir, err := s.open(false, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	d := int(dir.Fd())
	// Losing the key first would strand an unreadable login. An interruption
	// after removing the login leaves a reusable, still-private key instead.
	if unix.Unlinkat(d, s.login, 0) != nil || dir.Sync() != nil || unix.Unlinkat(d, keyName, 0) != nil || dir.Sync() != nil {
		return errLocal
	}
	s.key, s.last = nil, nil
	return nil
}
