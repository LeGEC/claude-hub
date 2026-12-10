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
func (e *StaleError) Kill(grace time.Duration) {
	if e.PID <= 0 || e.UID != os.Getuid() || e.PID == os.Getpid() {
		return
	}
	if syscall.Kill(e.PID, syscall.SIGTERM) != nil {
		return
	}
	for deadline := time.Now().Add(grace); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if syscall.Kill(e.PID, 0) != nil {
			return
		}
	}
	log.Printf("handoff: pid %d still runs after SIGTERM: SIGKILL", e.PID)
	_ = syscall.Kill(e.PID, syscall.SIGKILL)
}
