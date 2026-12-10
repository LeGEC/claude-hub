// Package build identifies a claude-hub binary by a hash of its file.
package build

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"sync"
)

// HashFile returns a short hash of the file at path.
func HashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil))[:16], nil
}

// Hash returns the hash of the running binary. Call it at startup where
// /proc is absent: then it reads the file at the binary's path, which a
// new build may have replaced since the process started.
var Hash = sync.OnceValues(func() (string, error) {
	// On Linux, this is the file that runs, also after a new build
	// replaced it at its path.
	if hash, err := HashFile("/proc/self/exe"); err == nil {
		return hash, nil
	}
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	return HashFile(path)
})
