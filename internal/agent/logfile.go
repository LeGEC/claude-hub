package agent

import (
	"bufio"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"claude-hub/internal/wire"
)

// logKeep is how long the log file of an ended session stays.
const logKeep = 7 * 24 * time.Hour

// logLine is one line of a log file: the first one has Start and Time,
// the others are entries. See "Log files" in design/SPEC.md.
type logLine struct {
	Start *wire.Frame     `json:"start,omitempty"`
	Time  int64           `json:"time,omitempty"`
	Src   string          `json:"src,omitempty"`
	Data  json.RawMessage `json:"data,omitempty"`
	MS    int64           `json:"ms,omitempty"` // an entry: when it was logged, Unix milliseconds
}

func (a *Agent) logPath(id string) string {
	return filepath.Join(a.cfg.LogDir, id+".jsonl")
}

// openLog creates the log file of a new session. a.mu must be held.
func (a *Agent) openLog(id string, s *session) {
	if a.cfg.LogDir == "" || strings.ContainsAny(id, "/\x00") {
		return
	}
	f, err := os.OpenFile(a.logPath(id), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		log.Printf("log file of session %s: %v", id, err)
		return
	}
	s.file = f
	line, _ := json.Marshal(logLine{Start: &s.meta, Time: time.Now().Unix()})
	_, _ = f.Write(append(line, '\n'))
}

// writeLog appends an entry to the session's log file, if it has one.
func writeLog(s *session, e entry) {
	if s.file == nil {
		return
	}
	line, _ := json.Marshal(logLine{Src: e.src, Data: e.data, MS: e.ms})
	if _, err := s.file.Write(append(line, '\n')); err != nil {
		log.Printf("log file %s: %v: the log continues in memory only", s.file.Name(), err)
		_ = s.file.Close()
		s.file = nil
	}
}

// loadLogs reads the log files that a previous agent process left: its
// sessions come back, exited. It removes the files of the sessions that
// ended long ago. If the directory cannot be used, the agent keeps the logs
// in memory only.
func (a *Agent) loadLogs() {
	if a.cfg.LogDir == "" {
		return
	}
	if err := os.MkdirAll(a.cfg.LogDir, 0o700); err != nil {
		log.Printf("no log files, the logs stay in memory only: %v", err)
		a.cfg.LogDir = ""
		return
	}
	if probe, err := os.CreateTemp(a.cfg.LogDir, ".probe-"); err != nil {
		log.Printf("no log files, the logs stay in memory only: %v", err)
		a.cfg.LogDir = ""
		return
	} else {
		_ = probe.Close()
		_ = os.Remove(probe.Name())
	}
	files, _ := filepath.Glob(filepath.Join(a.cfg.LogDir, "*.jsonl"))
	type loaded struct {
		id   string
		time int64
		s    *session
	}
	var all []loaded
	for _, path := range files {
		id := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		s, started, err := readLog(path)
		if err != nil {
			log.Printf("log file %s ignored: %v", path, err)
			continue
		}
		if st, err := os.Stat(path); err == nil && s.exited && time.Since(st.ModTime()) > logKeep {
			_ = os.Remove(path)
			continue
		}
		if !s.exited {
			// Its claude ended with the previous agent process.
			if f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
				s.file = f
			}
			a.exitLocked(id, s, -1, "the agent restarted")
		}
		all = append(all, loaded{id, started, s})
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].time < all[j].time })
	for _, l := range all {
		a.sessions[l.id] = l.s
		a.order = append(a.order, l.id)
	}
	if len(all) > 0 {
		log.Printf("%d session(s) of a previous agent process loaded from %s", len(all), a.cfg.LogDir)
	}
}

// readLog reads one log file.
func readLog(path string) (*session, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), wire.MaxLine+1024)
	s := &session{}
	var started int64
	for first := true; sc.Scan(); first = false {
		var l logLine
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			if first {
				return nil, 0, err
			}
			break // a line cut by a crash: the log ends before it
		}
		if first {
			if l.Start == nil {
				return nil, 0, os.ErrInvalid
			}
			s.meta, started = *l.Start, l.Time
			continue
		}
		s.log = append(s.log, entry{l.Src, append(json.RawMessage{}, l.Data...), l.MS})
		s.exited = l.Src == wire.SrcAgent
	}
	return s, started, sc.Err()
}
