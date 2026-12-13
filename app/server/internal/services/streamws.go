package services

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/sushazhi/fnos-logmanager/internal/config"
	"github.com/sushazhi/fnos-logmanager/internal/utils"
)

// WebSocket operation types (mirrors frontend protocol).
const (
	wsTypeConnected    = "connected"
	wsTypeSubscribed   = "subscribed"
	wsTypeUnsubscribed = "unsubscribed"
	wsTypeData         = "data"
	wsTypeError        = "error"
	wsTypeFileDeleted  = "file_deleted"
	wsTypeFileRotated  = "file_rotated"
	wsTypePong         = "pong"
)

// WSClientConfig holds common WebSocket client configuration.
type WSClientConfig struct {
	MaxConnections    int
	HeartbeatInterval time.Duration
	ReadTimeout       time.Duration
	ReadLimit         int64
}

// DefaultWSConfig returns sensible defaults for WebSocket stream services.
func DefaultWSConfig() WSClientConfig {
	return WSClientConfig{
		MaxConnections:    20,
		HeartbeatInterval: 30 * time.Second,
		ReadTimeout:       60 * time.Second,
		ReadLimit:         4096,
	}
}

// wsConnTracker tracks WebSocket connection counts per IP.
type wsConnTracker struct {
	mu       sync.Mutex
	counts   map[string]int32
	maxPerIP int
}

func newConnTracker(maxPerIP int) *wsConnTracker {
	return &wsConnTracker{
		counts:   make(map[string]int32),
		maxPerIP: maxPerIP,
	}
}

func (t *wsConnTracker) tryAcquire(ip string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.counts[ip]
	if int(c) >= t.maxPerIP {
		return false
	}
	t.counts[ip] = c + 1
	return true
}

func (t *wsConnTracker) release(ip string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.counts[ip]
	if c <= 1 {
		delete(t.counts, ip)
	} else {
		t.counts[ip] = c - 1
	}
}

// wsConnCount tracks active connections per IP. Keep the check and increment
// under one lock so rejected upgrades never consume a slot and concurrent
// disconnects cannot delete a newly-created counter.
type wsConnCount struct {
	mu     sync.Mutex
	counts map[string]int
	max    int
}

func newWSConnCount(max int) *wsConnCount {
	return &wsConnCount{counts: make(map[string]int), max: max}
}

func (w *wsConnCount) inc(ip string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.counts[ip] >= w.max {
		return false
	}
	w.counts[ip]++
	return true
}

func (w *wsConnCount) dec(ip string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if count := w.counts[ip]; count <= 1 {
		delete(w.counts, ip)
	} else {
		w.counts[ip] = count - 1
	}
}

// wsUpgrader returns a configured websocket.Upgrader.
func wsUpgrader() websocket.Upgrader {
	return websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		CheckOrigin: func(r *http.Request) bool {
			// Gateway terminates TLS/WS and handles origin validation — proxy is trusted
			if config.IsGatewayMode() {
				return true
			}
			origin := r.Header.Get("Origin")
			if origin == "" {
				// Allow empty origin (native clients / same-origin fetches may omit it)
				return true
			}
			return utils.IsValidOrigin(origin, r.Host)
		},
	}
}

// ----------------------------------------------------------------
// Log Stream WebSocket
// ----------------------------------------------------------------

// logStreamClient represents a log file tail WebSocket client.
type logStreamClient struct {
	ws         *websocket.Conn
	filePath   string
	lastSize   int64
	cancel     chan struct{}
	cancelOnce sync.Once // FIX(bug 22/23): guard close(cancel) so a ticker or a
	// subsequent poll can never double-close the channel (panic) or leak a
	// goroutine/ticker.
	pollTicker *time.Ticker // FIX(bug 22): active poll ticker, stopped on
	// cleanup/unsubscribe so re-subscribes don't leak a ticker each time.
}

// stopOnce marks the client's cancel channel closed exactly once. Safe to call
// multiple times from the main loop, the cleanup defer, and pollLogFile.
func (c *logStreamClient) stop() {
	c.cancelOnce.Do(func() { close(c.cancel) })
}

// wsWriteJSON writes a JSON message to the client, setting a fresh write
// deadline immediately before each write. FIX(bug 6): gorilla's write deadline
// is persistent — a single SetWriteDeadline(now+10s) on each heartbeat means
// every data write more than 10s later silently fails (the error is ignored).
// Setting it right before every write keeps data flowing the whole 30s window
// between heartbeats.
func (c *logStreamClient) wsWriteJSON(v interface{}) error {
	if c.ws == nil {
		return nil
	}
	c.ws.SetWriteDeadline(time.Now().Add(15 * time.Second))
	return c.ws.WriteJSON(v)
}

var (
	logStreamUpgrader = wsUpgrader()
	logStreamConns    = newWSConnCount(5) // max 5 connections per IP
	logStreamClients  sync.Map            // map[*websocket.Conn]*logStreamClient
)

// ServeLogStreamWS handles the log file stream WebSocket connection.
func ServeLogStreamWS(w http.ResponseWriter, r *http.Request) {
	clientIP := utils.GetClientIP(r)

	// Authenticate
	if !authenticateWS(r, clientIP, "/api/logs/stream") {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	// Rate limit per IP
	if !logStreamConns.inc(clientIP) {
		http.Error(w, "SSE 连接数超过限制", http.StatusTooManyRequests)
		return
	}
	defer logStreamConns.dec(clientIP)

	conn, err := logStreamUpgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Warn("log stream WebSocket upgrade failed", "error", err, "clientIP", clientIP)
		return
	}

	slog.Info("log stream WebSocket client connected", "clientIP", clientIP)

	conn.WriteJSON(map[string]string{"type": wsTypeConnected})

	cfg := DefaultWSConfig()
	conn.SetReadLimit(cfg.ReadLimit)
	conn.SetReadDeadline(time.Now().Add(cfg.ReadTimeout))
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(cfg.ReadTimeout))
		return nil
	})

	heartbeatTicker := time.NewTicker(cfg.HeartbeatInterval)
	defer heartbeatTicker.Stop()

	client := &logStreamClient{ws: conn, cancel: make(chan struct{})}
	defer cleanupLogStream(client)

	// Message handler goroutine
	msgCh := make(chan []byte, 16)
	go func() {
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				close(msgCh)
				return
			}
			select {
			case msgCh <- msg:
			case <-client.cancel:
				return
			}
		}
	}()

	// Poll ticker channel: nil means not polling (select ignores nil channels)
	var pollC <-chan time.Time

	for {
		select {
		case msg, ok := <-msgCh:
			if !ok {
				return
			}
			pollC = handleLogStreamMessage(conn, msg, client, pollC)

		case <-pollC:
			pollLogFile(client)

		case <-heartbeatTicker.C:
			// FIX(bug 6): set the write deadline immediately before the write.
			// Do not keep a long-lived deadline set at heartbeat time.
			conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
			if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}

		case <-client.cancel:
			return
		}
	}
}

// handleLogStreamMessage processes a log stream message and returns the updated poll channel.
func handleLogStreamMessage(conn *websocket.Conn, msg []byte, client *logStreamClient, currentPollC <-chan time.Time) <-chan time.Time {
	var message struct {
		Type         string `json:"type"`
		FilePath     string `json:"filePath"`
		PollInterval int    `json:"pollInterval"`
	}
	if err := json.Unmarshal(msg, &message); err != nil {
		conn.WriteJSON(map[string]string{"type": wsTypeError, "message": "Invalid message format"})
		return currentPollC
	}

	switch message.Type {
	case "ping":
		conn.WriteJSON(map[string]string{"type": wsTypePong})
		return currentPollC

	case "subscribe":
		if message.FilePath == "" {
			conn.WriteJSON(map[string]string{"type": wsTypeError, "message": "Missing filePath"})
			return currentPollC
		}

		// Security check
		if !utils.IsAllowedPath(message.FilePath, config.Get().LogDirs) {
			conn.WriteJSON(map[string]string{"type": wsTypeError, "message": "Path not allowed"})
			return currentPollC
		}

		// FIX(bug 24): capture the stat result and reuse it; the previous
		// code re-ran os.Stat and ignored its error, leaving info possibly
		// nil (nil-pointer panic on info.Size()). We only accept regular
		// files.
		info, err := os.Stat(message.FilePath)
		if err != nil || !info.Mode().IsRegular() {
			if os.IsNotExist(err) {
				conn.WriteJSON(map[string]string{"type": wsTypeError, "message": "File not found"})
			} else {
				conn.WriteJSON(map[string]string{"type": wsTypeError, "message": "文件不可读"})
			}
			return currentPollC
		}

		client.filePath = message.FilePath
		client.lastSize = info.Size()

		pollInterval := message.PollInterval
		if pollInterval < 500 {
			pollInterval = 1000
		}

		newTicker := time.NewTicker(time.Duration(pollInterval) * time.Millisecond)
		pollC := newTicker.C

		logStreamClients.Store(conn, client)

		// FIX(bug 22): track the active ticker on the client so cleanup can
		// stop it, instead of spawning a goroutine that leaks (the old
		// goroutine waited on client.cancel which was never closed). Use a
		// single "poll ticker" field: stopping a stale one on re-subscribe
		// is harmless.
		client.pollTicker = newTicker

		client.wsWriteJSON(map[string]interface{}{
			"type":        wsTypeSubscribed,
			"filePath":    message.FilePath,
			"initialSize": info.Size(),
		})

		slog.Info("client subscribed to log stream", "filePath", message.FilePath)
		return pollC

	case "unsubscribe":
		client.filePath = ""
		logStreamClients.Delete(conn)
		if client.pollTicker != nil {
			client.pollTicker.Stop()
			client.pollTicker = nil
		}
		client.wsWriteJSON(map[string]string{"type": wsTypeUnsubscribed})
		return nil
	}
	return currentPollC
}

func pollLogFile(client *logStreamClient) {
	if client.filePath == "" {
		return
	}

	info, err := os.Stat(client.filePath)
	if err != nil {
		if os.IsNotExist(err) {
			client.wsWriteJSON(map[string]interface{}{
				"type":     wsTypeFileDeleted,
				"filePath": client.filePath,
			})
			// FIX(bug 23): use the once-guarded stop() so a later poll (if the
			// ticker still fires once more) cannot panic on double close.
			client.stop()
		}
		return
	}

	currentSize := info.Size()

	// File rotated/truncated
	if currentSize < client.lastSize {
		client.lastSize = 0
		client.wsWriteJSON(map[string]interface{}{
			"type":     wsTypeFileRotated,
			"filePath": client.filePath,
		})
	}

	// New content
	if currentSize > client.lastSize {
		// FIX(bug 7): read in bounded chunks so a single file can be much
		// larger than the 1 MiB chunk cap without permanently skipping data.
		// The old code capped readSize at 1 MiB but then unconditionally set
		// client.lastSize = currentSize, so every byte past (lastSize+1MiB) was
		// never delivered again. Now we advance lastSize only by the bytes
		// actually read; leftover bytes are delivered on the next poll.
		remaining := currentSize - client.lastSize
		readSize := remaining
		if readSize > 1024*1024 {
			readSize = 1024 * 1024
		}

		buf := make([]byte, readSize)
		f, err := os.Open(client.filePath)
		if err != nil {
			return
		}

		n, err := f.ReadAt(buf, client.lastSize)
		f.Close()
		if n == 0 {
			// Nothing read (e.g. file shrank between stat and open) — do not
			// advance lastSize, just retry next poll.
			return
		}

		content := string(buf[:n])
		content = utils.FilterSensitiveInfo(content)

		client.wsWriteJSON(map[string]interface{}{
			"type":      wsTypeData,
			"content":   content,
			"filePath":  client.filePath,
			"offset":    client.lastSize,
			"totalSize": currentSize,
		})

		client.lastSize += int64(n)
	}
}

func cleanupLogStream(client *logStreamClient) {
	// FIX(bug 22): stop the active poll ticker and signal cancellation so the
	// read loop and any ticker goroutine terminate instead of leaking.
	if client.pollTicker != nil {
		client.pollTicker.Stop()
		client.pollTicker = nil
	}
	client.stop()
	logStreamClients.Delete(client.ws)
	client.ws.Close()
}

// CloseLogStreamWS closes all log stream connections.
func CloseLogStreamWS() {
	logStreamClients.Range(func(key, value interface{}) bool {
		if client, ok := value.(*logStreamClient); ok {
			client.ws.WriteMessage(websocket.CloseMessage,
				websocket.FormatCloseMessage(1001, "Server shutting down"))
			client.ws.Close()
		}
		return true
	})
}

// ----------------------------------------------------------------
// Docker Log Stream WebSocket
// ----------------------------------------------------------------

// dockerStreamClient represents a docker log follow WebSocket client.
type dockerStreamClient struct {
	ws               *websocket.Conn
	container        string
	dockerProcess    *exec.Cmd
	processCancel    context.CancelFunc
	processGeneration uint64
	processMu        sync.Mutex
	cancel           chan struct{}
	cancelOnce       sync.Once
	writeMu          sync.Mutex
}

// stopDockerStreamProcess invalidates the current subscription before stopping
// its process. The process Wait goroutine then knows it belongs to an old
// generation and cannot affect a replacement subscription.
func stopDockerStreamProcess(client *dockerStreamClient) {
	client.processMu.Lock()
	client.processGeneration++
	cmd := client.dockerProcess
	cancel := client.processCancel
	client.dockerProcess = nil
	client.processCancel = nil
	client.processMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func cleanupDockerStream(client *dockerStreamClient) {
	client.cancelOnce.Do(func() { close(client.cancel) })
	stopDockerStreamProcess(client)
	dockerStreamClients.Delete(client.ws)
	_ = client.ws.Close()
}

func (c *dockerStreamClient) writeJSON(v interface{}) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.ws == nil {
		return nil
	}
	c.ws.SetWriteDeadline(time.Now().Add(15 * time.Second))
	return c.ws.WriteJSON(v)
}

func (c *dockerStreamClient) writeJSONForGeneration(generation uint64, v interface{}) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	c.processMu.Lock()
	current := c.processGeneration == generation
	c.processMu.Unlock()
	if !current || c.ws == nil {
		return nil
	}
	c.ws.SetWriteDeadline(time.Now().Add(15 * time.Second))
	return c.ws.WriteJSON(v)
}

func (c *dockerStreamClient) writeMessage(messageType int, data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.ws == nil {
		return nil
	}
	c.ws.SetWriteDeadline(time.Now().Add(15 * time.Second))
	return c.ws.WriteMessage(messageType, data)
}

var (
	dockerStreamUpgrader = wsUpgrader()
	dockerStreamConns    = newWSConnCount(3) // max 3 connections per IP
	dockerStreamClients  sync.Map            // map[*websocket.Conn]*dockerStreamClient
)

// ServeDockerStreamWS handles the docker log stream WebSocket connection.
func ServeDockerStreamWS(w http.ResponseWriter, r *http.Request) {
	clientIP := utils.GetClientIP(r)

	// Authenticate
	if !authenticateWS(r, clientIP, "/api/docker/stream") {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	// Rate limit per IP
	if !dockerStreamConns.inc(clientIP) {
		http.Error(w, "SSE 连接数超过限制", http.StatusTooManyRequests)
		return
	}
	defer dockerStreamConns.dec(clientIP)

	conn, err := dockerStreamUpgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Warn("docker stream WebSocket upgrade failed", "error", err, "clientIP", clientIP)
		return
	}

	slog.Info("docker stream WebSocket client connected", "clientIP", clientIP)

	client := &dockerStreamClient{ws: conn, cancel: make(chan struct{})}
	defer cleanupDockerStream(client)
	client.writeJSON(map[string]string{"type": wsTypeConnected})

	cfg := DefaultWSConfig()
	conn.SetReadLimit(cfg.ReadLimit)
	conn.SetReadDeadline(time.Now().Add(cfg.ReadTimeout))
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(cfg.ReadTimeout))
		return nil
	})

	heartbeatTicker := time.NewTicker(cfg.HeartbeatInterval)
	defer heartbeatTicker.Stop()

	// Message handler goroutine
	msgCh := make(chan []byte, 16)
	go func() {
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				close(msgCh)
				return
			}
			select {
			case msgCh <- msg:
			case <-client.cancel:
				return
			}
		}
	}()

	for {
		select {
		case msg, ok := <-msgCh:
			if !ok {
				return
			}
			handleDockerStreamMessage(conn, msg, client)

		case <-heartbeatTicker.C:
			if err := client.writeMessage(websocket.PingMessage, nil); err != nil {
				return
			}

		case <-client.cancel:
			return
		}
	}
}

func handleDockerStreamMessage(conn *websocket.Conn, msg []byte, client *dockerStreamClient) {
	var message struct {
		Type      string `json:"type"`
		Container string `json:"container"`
	}
	if err := json.Unmarshal(msg, &message); err != nil {
		client.writeJSON(map[string]string{"type": wsTypeError, "message": "Invalid message format"})
		return
	}

	switch message.Type {
	case "ping":
		client.writeJSON(map[string]string{"type": wsTypePong})

	case "subscribe":
		if message.Container == "" {
			client.writeJSON(map[string]string{"type": wsTypeError, "message": "Missing container name"})
			return
		}

		if !utils.IsValidContainerName(message.Container) {
			client.writeJSON(map[string]string{"type": wsTypeError, "message": "Invalid container name"})
			return
		}

		// Replace only the previous subscription; do not cancel the WebSocket.
		stopDockerStreamProcess(client)

		client.container = message.Container
		processCtx, processCancel := context.WithCancel(context.Background())
		cmd := exec.CommandContext(processCtx, "docker", "logs", "--tail", "0", message.Container, "-f")
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			processCancel()
			client.writeJSON(map[string]string{"type": wsTypeError, "message": err.Error()})
			return
		}
		stderr, err := cmd.StderrPipe()
		if err != nil {
			processCancel()
			client.writeJSON(map[string]string{"type": wsTypeError, "message": err.Error()})
			return
		}

		if err := cmd.Start(); err != nil {
			processCancel()
			client.writeJSON(map[string]string{"type": wsTypeError, "message": err.Error()})
			return
		}

		client.processMu.Lock()
		client.processGeneration++
		generation := client.processGeneration
		client.dockerProcess = cmd
		client.processCancel = processCancel
		client.processMu.Unlock()
		client.container = message.Container
		dockerStreamClients.Store(conn, client)

		client.writeJSON(map[string]interface{}{
			"type":      wsTypeSubscribed,
			"container": message.Container,
		})

		// Read stdout in background
		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := stdout.Read(buf)
				if n > 0 {
					content := utils.FilterSensitiveInfo(string(buf[:n]))
					client.writeJSONForGeneration(generation, map[string]interface{}{
						"type":    wsTypeData,
						"content": content,
					})
				}
				if err != nil {
					return
				}
			}
		}()

		// Read stderr in background
		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := stderr.Read(buf)
				if n > 0 {
					content := utils.FilterSensitiveInfo(string(buf[:n]))
					client.writeJSONForGeneration(generation, map[string]interface{}{
						"type":    wsTypeData,
						"content": content,
					})
				}
				if err != nil {
					return
				}
			}
		}()

		// Each Wait goroutine is scoped to one subscription generation. An old
		// process exiting after a resubscribe must not terminate the new stream.
		go func() {
			waitErr := cmd.Wait()
			processCancel()
			client.processMu.Lock()
			current := client.processGeneration == generation
			if current {
				client.dockerProcess = nil
				client.processCancel = nil
			}
			client.processMu.Unlock()
			if current && waitErr != nil {
				client.writeJSONForGeneration(generation, map[string]interface{}{
					"type":    wsTypeError,
					"message": "Docker process exited",
				})
			}
		}()

		slog.Info("client subscribed to docker stream", "container", message.Container)

	case "unsubscribe":
		stopDockerStreamProcess(client)
		client.container = ""
		dockerStreamClients.Delete(conn)
		client.writeJSON(map[string]string{"type": wsTypeUnsubscribed})
	}
}



// CloseDockerStreamWS closes all docker stream connections.
func CloseDockerStreamWS() {
	dockerStreamClients.Range(func(key, value interface{}) bool {
		if client, ok := value.(*dockerStreamClient); ok {
			stopDockerStreamProcess(client)
			client.ws.WriteMessage(websocket.CloseMessage,
				websocket.FormatCloseMessage(1001, "Server shutting down"))
			client.ws.Close()
		}
		return true
	})
}

// ----------------------------------------------------------------
// Authentication helper for WebSocket connections
// ----------------------------------------------------------------

func authenticateWS(r *http.Request, clientIP string, path string) bool {
	if config.IsGatewayMode() {
		uid := r.Header.Get("X-Trim-Userid")
		// The X-Trim-Userid header is only trustworthy when the connection
		// genuinely comes from the local gateway proxy (loopback). Otherwise
		// a remote client could forge the header and impersonate any user,
		// exactly as the HTTP-side ValidateToken middleware enforces.
		if uid != "" && utils.IsLoopbackAddr(r.RemoteAddr) {
			// Gateway handles auth; reuse a per-user session to avoid
			// unbounded session growth on every WS reconnect.
			GetOrCreateUserSession(uid)
			return true
		}
		if uid != "" {
			AddAuditLog("auth_failed", map[string]interface{}{
				"path":       path,
				"clientIP":   clientIP,
				"ws":         true,
				"reason":     "x-trim-userid from non-loopback",
				"remoteAddr": r.RemoteAddr,
			}, nil)
		}
		// Fall through to token validation for legitimate remote clients.
	}

	token := getSessionToken(r)
	if token == "" || !ValidateSession(token) {
		AddAuditLog("auth_failed", map[string]interface{}{
			"path":     path,
			"clientIP": clientIP,
			"ws":       true,
		}, nil)
		return false
	}

	return true
}
