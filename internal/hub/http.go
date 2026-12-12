package hub

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"strings"
)

//go:embed web
var webFS embed.FS

const cookieName = "claude_hub_token"

// Handler returns the HTTP handler: the GUI and the /api/ endpoints.
func (h *Hub) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(webFS, "web")
	files := http.FileServer(http.FS(static))
	// no-cache: after an upgrade, the page reloads and must get the files
	// of the new build (embedded files have no date to revalidate).
	mux.Handle("GET /", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	}))
	mux.HandleFunc("GET /api/agents", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, h.Agents()) })
	mux.HandleFunc("POST /api/agents/{name}/upgrade", func(w http.ResponseWriter, r *http.Request) {
		hash, err := h.UpgradeAgent(r.PathValue("name"))
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, map[string]string{"build": hash})
	})
	mux.HandleFunc("POST /api/sessions/{id}/move", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Agent string `json:"agent"`
		}
		if !readJSON(w, r, &body) {
			return
		}
		id, err := h.MoveSession(r.PathValue("id"), body.Agent)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, map[string]string{"id": id})
	})
	mux.HandleFunc("DELETE /api/agents/{name}", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, h.StopAgent(r.PathValue("name")))
	})
	mux.HandleFunc("GET /api/sessions", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, h.Sessions()) })
	mux.HandleFunc("POST /api/sessions", func(w http.ResponseWriter, r *http.Request) {
		var o StartOptions
		if !readJSON(w, r, &o) {
			return
		}
		id, err := h.StartSession(o)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, map[string]string{"id": id})
	})
	mux.HandleFunc("POST /api/sessions/{id}/messages", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Text string `json:"text"`
		}
		if !readJSON(w, r, &body) {
			return
		}
		writeErr(w, h.SendMessage(r.PathValue("id"), body.Text))
	})
	mux.HandleFunc("POST /api/sessions/{id}/permissions/{req}", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Allow        bool            `json:"allow"`
			Message      string          `json:"message"`
			UpdatedInput json.RawMessage `json:"updated_input"`
		}
		if !readJSON(w, r, &body) {
			return
		}
		writeErr(w, h.AnswerPermission(r.PathValue("id"), r.PathValue("req"), body.Allow, body.Message, body.UpdatedInput))
	})
	mux.HandleFunc("POST /api/sessions/{id}/interrupt", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, h.Interrupt(r.PathValue("id")))
	})
	mux.HandleFunc("POST /api/sessions/{id}/permission-mode", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Mode string `json:"mode"`
		}
		if !readJSON(w, r, &body) {
			return
		}
		writeErr(w, h.SetPermissionMode(r.PathValue("id"), body.Mode))
	})
	mux.HandleFunc("POST /api/sessions/{id}/model", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		if !readJSON(w, r, &body) {
			return
		}
		writeErr(w, h.SetModel(r.PathValue("id"), body.Model))
	})
	mux.HandleFunc("POST /api/sessions/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, h.StopSession(r.PathValue("id")))
	})
	mux.HandleFunc("POST /api/sessions/{id}/resume", func(w http.ResponseWriter, r *http.Request) {
		id, err := h.ResumeSession(r.PathValue("id"))
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, map[string]string{"id": id})
	})
	mux.HandleFunc("GET /api/sessions/{id}/events", h.serveEvents)
	mux.HandleFunc("GET /api/conversations", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, h.Conversations()) })
	mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, h.Version()) })
	mux.HandleFunc("POST /api/upgrade", func(w http.ResponseWriter, r *http.Request) {
		hash, err := h.Upgrade()
		if err != nil {
			writeErr(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]string{"build": hash})
	})
	mux.HandleFunc("POST /api/revert", func(w http.ResponseWriter, r *http.Request) {
		hash, err := h.Revert()
		if err != nil {
			writeErr(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]string{"build": hash})
	})
	mux.HandleFunc("POST /api/vk", func(w http.ResponseWriter, r *http.Request) {
		var o VKOptions
		if !readJSON(w, r, &o) {
			return
		}
		name, err := h.AddVK(o)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, map[string]string{"agent": name})
	})
	return h.guard(mux)
}

// guard checks the Host header and the token, and handles the /?token= login.
func (h *Hub) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The GUI shows HTML from Claude in sandboxed srcdoc frames (app.js).
		// No frame may load a URL: a rendered view cannot navigate itself
		// to send data out. A srcdoc frame inherits this policy too.
		w.Header().Set("Content-Security-Policy", "frame-src 'none'")
		// DNS rebinding cannot reach a TLS listener: the browser checks the
		// certificate against the name of the attacker's page, and fails.
		if r.TLS == nil && !loopbackHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if t := r.URL.Query().Get("token"); r.URL.Path == "/" && t != "" {
			if !h.tokenOK(t) {
				http.Error(w, "bad token", http.StatusUnauthorized)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: cookieName, Value: t, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode,
				Secure: r.TLS != nil})
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		t := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if c, err := r.Cookie(cookieName); err == nil && t == "" {
			t = c.Value
		}
		if !h.tokenOK(t) {
			http.Error(w, "unauthorized: open the URL printed by the hub", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func loopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func (h *Hub) serveEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	id := r.PathValue("id")
	h.mu.Lock()
	_, exists := h.sessions[id]
	h.mu.Unlock()
	if !exists {
		writeErr(w, errNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	_ = h.follow(r.Context(), id, func(e Entry) error {
		b, _ := json.Marshal(e)
		if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", e.Seq, b); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	})
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if r.ContentLength == 0 {
		return true
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v); err != nil {
		http.Error(w, "bad JSON: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	var conflict conflictError
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, errNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, errInvalid):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, errNotConnected), errors.Is(err, errTooOld), errors.As(err, &conflict):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		http.Error(w, err.Error(), http.StatusBadGateway)
	}
}
