// Package build identifies a claude-hub binary by a hash of its file.
package build

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"sync"
)

// SumFile returns the SHA-256 of the file at path, in hexadecimal.
func SumFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// Short returns the short form of a SHA-256: what the hub shows, and what
// names a copy of the binary.
func Short(sum string) string {
	if len(sum) > 16 {
		return sum[:16]
	}
	return sum
}

// HashFile returns the short hash of the file at path.
func HashFile(path string) (string, error) {
	sum, err := SumFile(path)
	return Short(sum), err
}

// Open opens the binary that runs. On Linux this is the file of the
// process, also after a new build replaced it at its path. Where /proc is
// absent, it is the file at the binary's path: call Sum at startup there.
func Open() (*os.File, error) {
	if f, err := os.Open("/proc/self/exe"); err == nil {
		return f, nil
	}
	path, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return os.Open(path)
}

// Sum returns the SHA-256 of the running binary.
var Sum = sync.OnceValues(func() (string, error) {
	f, err := Open()
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
})

// Hash returns the short hash of the running binary.
func Hash() (string, error) {
	sum, err := Sum()
	return Short(sum), err
}
