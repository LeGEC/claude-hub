package handoff

import (
	"log"
	"os"
	"syscall"
	"time"
)

// Kill ends the stale hub of e: SIGTERM, then SIGKILL after grace if it
// still runs. It does nothing for an unknown process, for another user's
// process, or for this process.
func (e *StaleError) Kill(grace time.Duration) { kill(e.PID, e.UID, grace) }

// kill ends the process pid of user uid, with the limits of Kill.
func kill(pid, uid int, grace time.Duration) {
	if pid <= 0 || uid != os.Getuid() || pid == os.Getpid() {
		return
	}
	if syscall.Kill(pid, syscall.SIGTERM) != nil {
		return
	}
	for deadline := time.Now().Add(grace); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if syscall.Kill(pid, 0) != nil {
			return
		}
	}
	log.Printf("handoff: pid %d still runs after SIGTERM: SIGKILL", pid)
	_ = syscall.Kill(pid, syscall.SIGKILL)
}
