package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/gorilla/websocket"
)

// Interactive Claude sessions: one PTY per project (plus one "login" session).
// Sessions outlive page reloads; reconnecting replays recent output.

const scrollback = 512 * 1024

type client struct {
	ws *websocket.Conn
	mu sync.Mutex
}

const (
	writeWait = 10 * time.Second // a client that can't take data this long is dropped
	pingEvery = 20 * time.Second // keeps idle proxies from closing the socket, and detects dead peers
	pongWait  = 60 * time.Second
)

// write sends to one browser. It never blocks for long: output is broadcast from the PTY reader,
// so a stalled connection must not be allowed to stall Claude itself. On failure the socket is
// closed, which ends that client's read loop and removes it from the session.
func (c *client) write(typ int, b []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ws.SetWriteDeadline(time.Now().Add(writeWait))
	if err := c.ws.WriteMessage(typ, b); err != nil {
		c.ws.Close()
	}
}

type session struct {
	mu      sync.Mutex
	ptmx    *os.File
	cmd     *exec.Cmd
	buf     []byte
	clients map[*client]bool
	exited  bool
	killed  bool // stopped on request (Stop button), not a crash
	started time.Time
}

var (
	sessions   = map[string]*session{}
	sessionsMu sync.Mutex
	upgrader   = websocket.Upgrader{ReadBufferSize: 4096, WriteBufferSize: 4096, CheckOrigin: allowedOrigin}
)

// closeSessionLimit is the websocket close code (private range) sent when the session cap is hit.
// Keep in sync with TermView.tsx.
const closeSessionLimit = 4503

// maxSessions caps concurrent sessions; each is a Node process plus whatever tests it runs,
// all sharing the pod's memory limit.
func maxSessions() int {
	if n, err := strconv.Atoi(env("MAX_SESSIONS", "")); err == nil && n > 0 {
		return n
	}
	return 6
}

func (s *session) broadcast(typ int, b []byte) {
	s.mu.Lock()
	cs := make([]*client, 0, len(s.clients))
	for c := range s.clients {
		cs = append(cs, c)
	}
	s.mu.Unlock()
	for _, c := range cs {
		c.write(typ, b)
	}
}

func startPTY(key, dir string, args []string, cols, rows uint16) (*session, error) {
	bin, ok := findClaude()
	if strings.HasPrefix(key, "sh") { // plain shell in the project checkout (editor view)
		bin, ok = shellBin(), true
	}
	if !ok {
		return nil, &httpErr{500, "Claude Code CLI not found. Install it (https://claude.com/claude-code) or set CLAUDE_BIN."}
	}
	args, askTok := withMCP(key, args)
	bin, args, err := sandboxCmd(dir, bin, args, true)
	if err != nil {
		unregisterAsk(askTok)
		return nil, err
	}
	// Make the session (and the tests it runs) the OOM killer's preferred victim, so memory
	// pressure kills a session instead of the app and every other project's session with it.
	// Raising the score is allowed unprivileged and is inherited by all children; done in the
	// shell before exec so there's no window where the session runs with the default score.
	// Silently a no-op where /proc/self/oom_score_adj isn't writable (e.g. macOS).
	args = append([]string{"-c", `echo 1000 > /proc/self/oom_score_adj 2>/dev/null; exec "$@"`, "sh", bin}, args...)
	bin = "/bin/sh"
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "TERM=xterm-256color", "COLORTERM=truecolor")
	cmd.Env = append(cmd.Env, kubeEnv()...)
	if tok := githubToken(); tok != "" {
		// Lets `gh` and `git push` inside the session use the token saved in Settings.
		cmd.Env = append(cmd.Env, "GH_TOKEN="+tok, "GITHUB_TOKEN="+tok,
			"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=credential.https://github.com.helper",
			"GIT_CONFIG_VALUE_0=!gh auth git-credential")
	}
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
	if err != nil {
		unregisterAsk(askTok)
		return nil, err
	}
	s := &session{ptmx: ptmx, cmd: cmd, clients: map[*client]bool{}, started: time.Now()}
	go func() {
		chunk := make([]byte, 32*1024)
		for {
			n, err := ptmx.Read(chunk)
			if n > 0 {
				d := append([]byte(nil), chunk[:n]...)
				s.mu.Lock()
				s.buf = append(s.buf, d...)
				if len(s.buf) > scrollback {
					s.buf = s.buf[len(s.buf)-scrollback:]
				}
				s.mu.Unlock()
				s.broadcast(websocket.BinaryMessage, d)
			}
			if err != nil {
				break
			}
		}
		code := 0
		sig := ""
		if err := cmd.Wait(); err != nil {
			code = -1
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					sig = ws.Signal().String() // e.g. "killed" = SIGKILL, typically the OOM killer
				}
			}
		}
		s.mu.Lock()
		killed := s.killed
		s.mu.Unlock()
		reason := fmt.Sprintf("exit code %d", code)
		if sig != "" {
			reason = "signal: " + sig
		}
		if killed {
			reason = "stopped by user"
		}
		up := time.Since(s.started).Round(time.Second)
		log.Printf("session %s ended: %s after %s", key, reason, up)
		ptmx.Close()
		unregisterAsk(askTok)
		s.mu.Lock()
		s.exited = true
		s.mu.Unlock()
		msg, _ := json.Marshal(map[string]any{"type": "exit", "code": code, "reason": reason, "uptime": up.String()})
		s.broadcast(websocket.TextMessage, msg)
		sessionsMu.Lock()
		if sessions[key] == s {
			delete(sessions, key)
		}
		sessionsMu.Unlock()
	}()
	return s, nil
}

func sessionTarget(r *http.Request) (key, dir string, args []string, err error) {
	p := r.URL.Query().Get("project")
	if p == "login" {
		home, _ := os.UserHomeDir()
		return "login", home, []string{"auth", "login"}, nil
	}
	if r.URL.Query().Get("mode") == "shell" {
		var proj project
		if proj, err = getProject(p); err != nil {
			return
		}
		return "sh" + p, proj.Dir, nil, nil
	}
	cont := r.URL.Query().Get("continue") == "1"
	if p == "general" {
		// Not tied to any project: runs in its own scratch directory on the data volume.
		dir = filepath.Join(dataDir, "general")
		if err = os.MkdirAll(dir, 0o755); err != nil {
			return
		}
		if cont {
			args = []string{"--continue"}
		}
		if m := getSetting(generalModelKey); m != "" {
			args = append([]string{"--model", m}, args...)
		}
		return "general", dir, args, nil
	}
	proj, err := getProject(p)
	if err != nil {
		return
	}
	if cont {
		args = []string{"--continue"}
	}
	if m := proj.Model; m != "" {
		args = append([]string{"--model", m}, args...)
	}
	if r.URL.Query().Get("role") == "release" {
		// A second session next to the dev one, in the same checkout, for PRs, releases and deploys.
		args = append([]string{"--append-system-prompt", releasePrompt(r.URL.Query().Get("automerge") == "1")}, args...)
		return "r" + p, proj.Dir, args, nil
	}
	return "p" + p, proj.Dir, args, nil
}

// releasePrompt is the role given to the release session. Merging is only allowed when the user
// ticked the box; the prompt is the only gate, so the default is to ask first.
func releasePrompt(autoMerge bool) string {
	s := "You are the release session for this project. Another Claude session does the development; " +
		"you do not write features. Your job: check open pull requests and their CI status (gh pr list, gh pr checks), " +
		"merge PRs, create releases (tags/GitHub releases) and deploy. Never push to main directly."
	if autoMerge {
		return s + " The user has enabled auto-merge: merge a PR yourself once all its required CI checks have passed and it is mergeable. " +
			"Never merge with failing, pending or missing checks. Releasing and deploying still require the user's confirmation."
	}
	return s + " Auto-merge is off: report PR and CI status, and ask the user for confirmation before every merge, release and deploy."
}

func handleTerminalWS(w http.ResponseWriter, r *http.Request) {
	key, dir, args, err := sessionTarget(r)
	if err != nil {
		fail(w, err)
		return
	}
	u32 := func(k string, def uint16) uint16 {
		if n, err := strconv.Atoi(r.URL.Query().Get(k)); err == nil && n > 0 && n < 1000 {
			return uint16(n)
		}
		return def
	}
	cols, rows := u32("cols", 100), u32("rows", 30)

	sessionsMu.Lock()
	s := sessions[key]
	if s == nil && key != "login" && len(sessions) >= maxSessions() {
		n := len(sessions)
		sessionsMu.Unlock()
		reason := fmt.Sprintf("Too many running sessions (limit %d, set MAX_SESSIONS). Stop one first.", maxSessions())
		log.Printf("session %s refused: %d sessions running, limit %d", key, n, maxSessions())
		// A browser can't read the status of a failed websocket handshake, so accept the socket and
		// close it with a code the client recognises; otherwise it just retries silently forever.
		if ws, err := upgrader.Upgrade(w, r, nil); err == nil {
			ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(closeSessionLimit, reason), time.Now().Add(writeWait))
			ws.Close()
		}
		return
	}
	if s == nil {
		s, err = startPTY(key, dir, args, cols, rows)
		if err != nil {
			sessionsMu.Unlock()
			log.Printf("session %s failed to start: %v", key, err)
			fail(w, err)
			return
		}
		log.Printf("session %s started", key)
		sessions[key] = s
	}
	sessionsMu.Unlock()

	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		// Typically a rejected Origin behind a proxy; the browser only sees a failed socket.
		log.Printf("session %s websocket upgrade failed: %v (origin %q, host %q)", key, err, r.Header.Get("Origin"), r.Host)
		return
	}
	c := &client{ws: ws}
	s.mu.Lock()
	replay := append([]byte(nil), s.buf...)
	s.clients[c] = true
	s.mu.Unlock()
	pty.Setsize(s.ptmx, &pty.Winsize{Cols: cols, Rows: rows})
	if len(replay) > 0 {
		c.write(websocket.BinaryMessage, replay)
	}
	// Ping regularly; the browser answers automatically. No traffic for pongWait means the peer is gone.
	ws.SetReadDeadline(time.Now().Add(pongWait))
	ws.SetPongHandler(func(string) error { ws.SetReadDeadline(time.Now().Add(pongWait)); return nil })
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(pingEvery)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				c.write(websocket.PingMessage, nil)
			case <-done:
				return
			}
		}
	}()
	defer func() {
		close(done)
		s.mu.Lock()
		delete(s.clients, c)
		s.mu.Unlock()
		ws.Close()
	}()
	for {
		typ, data, err := ws.ReadMessage()
		if err != nil {
			// A normal tab close is not interesting; timeouts and abrupt drops explain reconnect loops.
			if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				log.Printf("session %s client disconnected: %v", key, err)
			}
			return
		}
		ws.SetReadDeadline(time.Now().Add(pongWait))
		if typ == websocket.BinaryMessage {
			s.ptmx.Write(data) // keystrokes
		} else {
			var m struct {
				Type       string
				Cols, Rows uint16
			}
			if json.Unmarshal(data, &m) == nil && m.Type == "resize" && m.Cols > 0 && m.Rows > 0 {
				pty.Setsize(s.ptmx, &pty.Winsize{Cols: m.Cols, Rows: m.Rows})
			}
		}
	}
}

// DELETE /api/terminal?project=… ends the session (used for "Restart").
func handleTerminalKill(w http.ResponseWriter, r *http.Request) {
	key, _, _, err := sessionTarget(r)
	if err != nil {
		fail(w, err)
		return
	}
	sessionsMu.Lock()
	s := sessions[key]
	sessionsMu.Unlock()
	if s != nil {
		s.mu.Lock()
		s.killed = true
		s.mu.Unlock()
		s.cmd.Process.Kill()
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// GET /api/terminal/sessions lists live sessions so the UI can show which projects are running.
func handleTerminalList(w http.ResponseWriter, r *http.Request) {
	sessionsMu.Lock()
	defer sessionsMu.Unlock()
	keys := []string{}
	for k := range sessions {
		keys = append(keys, k)
	}
	writeJSON(w, keys)
}
