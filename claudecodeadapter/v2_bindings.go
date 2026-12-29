package claudecodeadapter

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// The kit serializes binding calls under the session manager's lock.
type hostBinding struct{ id, cwd string }

func (*hostBinding) Create(string) (string, error) { return newClaudeSessionID(), nil }

func (b *hostBinding) CanResume(id, cwd string) bool {
	return id == b.id && claudeSessionIDPattern.MatchString(id) && filepath.IsAbs(b.cwd) && cwd == filepath.Clean(b.cwd)
}

func (b *hostBinding) Forget(id string) error {
	if b.id == id {
		b.id = ""
	}
	return nil
}

// A CLI client must know both an adapter-issued UUID and its workspace.
// Persist only the workspace digest. Claude owns the native history.
type sessionMarkers struct{}

func markerName(id string) string {
	if !claudeSessionIDPattern.MatchString(id) || id != strings.ToLower(id) {
		return ""
	}
	return fmt.Sprintf("session-v2-%x", sha256.Sum256([]byte(os.Getenv("CLAUDE_CONFIG_DIR")+"\x00"+id)))
}

func privateMode(info os.FileInfo) bool {
	return runtime.GOOS == "windows" || info.Mode().Perm()&0077 == 0
}

func openMarkers(create bool) (*os.Root, error) {
	dir, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(dir) {
		return nil, errors.New("no absolute user configuration directory")
	}
	dir = filepath.Join(dir, Name)
	if create {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || !privateMode(info) {
		return nil, errors.New("session directory is not private")
	}
	return os.OpenRoot(dir)
}

func (sessionMarkers) Create(cwd string) (string, error) {
	id := newClaudeSessionID()
	name := markerName(id)
	if name == "" {
		return "", errors.New("session ID unavailable")
	}
	root, err := openMarkers(true)
	if err != nil {
		return "", err
	}
	defer root.Close()
	f, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(cwd))
	_, writeErr := f.Write(digest[:])
	if err := errors.Join(writeErr, f.Close()); err != nil {
		_ = root.Remove(name)
		return "", err
	}
	return id, nil
}

func (sessionMarkers) CanResume(id, cwd string) bool {
	name := markerName(id)
	if name == "" {
		return false
	}
	root, err := openMarkers(false)
	if err != nil {
		return false
	}
	defer root.Close()
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || !privateMode(info) || info.Size() != sha256.Size {
		return false
	}
	f, err := root.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	got, err := io.ReadAll(io.LimitReader(f, sha256.Size+1))
	digest := sha256.Sum256([]byte(cwd))
	return err == nil && bytes.Equal(got, digest[:])
}

func (sessionMarkers) Forget(id string) error {
	name := markerName(id)
	if name == "" {
		return nil
	}
	root, err := openMarkers(false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("invalid session marker")
	}
	if err := root.Remove(name); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
