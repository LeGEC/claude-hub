package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"

	"claude-hub/internal/build"
	"claude-hub/internal/wire"
)

// binPrefix starts the name of a binary in the binary directory; the short
// hash follows.
const binPrefix = "claude-hub-"

// sumRE is a SHA-256 in hexadecimal. The hash of an upgrade names a file.
var sumRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// incoming is a binary that the hub sends in parts.
type incoming struct {
	sum  string    // the SHA-256 that it must have
	file *os.File  // a temporary file in the binary directory
	hash hash.Hash // of the parts so far
}

// binDir returns the directory of the binaries that the hub sends:
// cfg.BinDir, or a private temporary directory if that one cannot be
// written. a.mu must be held.
func (a *Agent) binDir() (string, error) {
	if dir := a.cfg.BinDir; dir != "" && a.binTmp == "" {
		if err := os.MkdirAll(dir, 0o700); err == nil {
			if probe, err := os.CreateTemp(dir, ".probe-"); err == nil {
				_ = probe.Close()
				_ = os.Remove(probe.Name())
				return dir, nil
			}
		}
		log.Printf("binary directory %s cannot be written: a temporary directory is used", dir)
	}
	if a.binTmp == "" {
		tmp, err := os.MkdirTemp("", "claude-hub-bin-")
		if err != nil {
			return "", err
		}
		a.binTmp = tmp
	}
	return a.binTmp, nil
}

// findBinary returns the path of a local file whose SHA-256 is sum: the
// file at the agent's own path, or the copy in the binary directory. It
// returns "" if there is none.
func (a *Agent) findBinary(sum string) string {
	var candidates []string
	if self, err := os.Executable(); err == nil {
		candidates = append(candidates, self)
	}
	a.mu.Lock()
	if dir, err := a.binDir(); err == nil {
		candidates = append(candidates, filepath.Join(dir, binPrefix+build.Short(sum)))
	}
	a.mu.Unlock()
	for _, path := range candidates {
		if got, err := build.SumFile(path); err == nil && got == sum {
			return path
		}
	}
	return ""
}

// beginReceive prepares the file for the binary of hash sum.
func (a *Agent) beginReceive(sum string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.dropIncomingLocked()
	dir, err := a.binDir()
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".part-")
	if err != nil {
		return err
	}
	a.incoming = &incoming{sum: sum, file: f, hash: sha256.New()}
	return nil
}

// receive takes one part. At the last part, it checks the hash and
// returns the path of the binary.
func (a *Agent) receive(f wire.Frame) (path string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	in := a.incoming
	if in == nil || in.sum != f.Build {
		return "", errors.New("upgrade refused: a part of a binary that was not asked for")
	}
	defer func() {
		if err != nil {
			a.dropIncomingLocked()
		}
	}()
	if _, err := in.file.Write(f.Bytes); err != nil {
		return "", fmt.Errorf("upgrade refused: %w", err)
	}
	_, _ = in.hash.Write(f.Bytes)
	if !f.Last {
		return "", nil
	}
	if got := hex.EncodeToString(in.hash.Sum(nil)); got != in.sum {
		return "", fmt.Errorf("upgrade refused: the binary that came has hash %s, not %s", got, in.sum)
	}
	if err := in.file.Chmod(0o755); err != nil {
		return "", fmt.Errorf("upgrade refused: %w", err)
	}
	if err := in.file.Close(); err != nil {
		return "", fmt.Errorf("upgrade refused: %w", err)
	}
	path = filepath.Join(filepath.Dir(in.file.Name()), binPrefix+build.Short(in.sum))
	if err := os.Rename(in.file.Name(), path); err != nil {
		return "", fmt.Errorf("upgrade refused: %w", err)
	}
	a.incoming = nil
	return path, nil
}

// dropIncomingLocked forgets a binary that did not come whole. a.mu must be held.
func (a *Agent) dropIncomingLocked() {
	if a.incoming == nil {
		return
	}
	_ = a.incoming.file.Close()
	_ = os.Remove(a.incoming.file.Name())
	a.incoming = nil
}

// pruneBinaries removes from the binary directory the binaries that are
// neither the one that runs nor the newest other one (the previous build),
// and the parts of a transfer that did not end.
func (a *Agent) pruneBinaries() {
	if a.cfg.BinDir == "" {
		return
	}
	self, _ := os.Executable()
	parts, _ := filepath.Glob(filepath.Join(a.cfg.BinDir, ".part-*"))
	for _, p := range parts {
		_ = os.Remove(p)
	}
	type bin struct {
		path string
		mod  int64
	}
	var others []bin
	paths, _ := filepath.Glob(filepath.Join(a.cfg.BinDir, binPrefix+"*"))
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil && p != self {
			others = append(others, bin{p, st.ModTime().UnixNano()})
		}
	}
	sort.Slice(others, func(i, j int) bool { return others[i].mod > others[j].mod })
	for i, b := range others {
		if i > 0 {
			_ = os.Remove(b.path)
		}
	}
}
