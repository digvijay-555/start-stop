package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

//go:embed public
var embeddedPublic embed.FS

const (
	defaultWriteWait      = 10 * time.Second
	defaultMaxMessageSize = 2048
	defaultMaxJSONBody    = 4096
)

type ServerConfig struct {
	Store                 *RoomStore
	StaticFS              fs.FS
	HeartbeatInterval     time.Duration
	CleanupInterval       time.Duration
	CreateRateLimitMax    int
	CreateRateLimitWindow time.Duration
	TrustProxy            *bool
}

type rateLimitEntry struct {
	count   int
	resetAt time.Time
}

type ipRateLimiter struct {
	mu      sync.Mutex
	max     int
	window  time.Duration
	entries map[string]rateLimitEntry
}

func newIPRateLimiter(max int, window time.Duration) *ipRateLimiter {
	return &ipRateLimiter{
		max:     max,
		window:  window,
		entries: make(map[string]rateLimitEntry),
	}
}

func (l *ipRateLimiter) allow(ip string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.entries) > 5000 {
		for k, v := range l.entries {
			if !v.resetAt.After(now) {
				delete(l.entries, k)
			}
		}
	}

	entry, ok := l.entries[ip]
	if !ok || !entry.resetAt.After(now) {
		l.entries[ip] = rateLimitEntry{
			count:   1,
			resetAt: now.Add(l.window),
		}
		return true
	}

	if entry.count >= l.max {
		return false
	}

	entry.count++
	l.entries[ip] = entry
	return true
}

type wsClient struct {
	hub    *roomHub
	conn   *websocket.Conn
	roomID string
	send   chan []byte
	isHost bool
	closed bool
}

type roomHub struct {
	mu    sync.Mutex
	rooms map[string]map[*wsClient]struct{}
}

func newRoomHub() *roomHub {
	return &roomHub{
		rooms: make(map[string]map[*wsClient]struct{}),
	}
}

func (h *roomHub) countsLocked(roomID string) (int, int) {
	set := h.rooms[roomID]
	if len(set) == 0 {
		return 0, 0
	}
	viewers := 0
	for c := range set {
		if !c.isHost {
			viewers++
		}
	}
	return len(set), viewers
}

func (h *roomHub) counts(roomID string) (int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.countsLocked(roomID)
}

func (h *roomHub) activeCount(roomID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.rooms[roomID])
}

func (h *roomHub) register(c *wsClient) (int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()

	set := h.rooms[c.roomID]
	if set == nil {
		set = make(map[*wsClient]struct{})
		h.rooms[c.roomID] = set
	}
	set[c] = struct{}{}
	return h.countsLocked(c.roomID)
}

func (h *roomHub) unregisterLocked(c *wsClient) bool {
	if c.closed {
		return false
	}
	c.closed = true
	close(c.send)
	if set, ok := h.rooms[c.roomID]; ok {
		delete(set, c)
		if len(set) == 0 {
			delete(h.rooms, c.roomID)
		}
	}
	return true
}

func (h *roomHub) unregister(c *wsClient) (bool, int) {
	h.mu.Lock()
	defer h.mu.Unlock()

	removed := h.unregisterLocked(c)
	_, viewers := h.countsLocked(c.roomID)
	return removed, viewers
}

func (h *roomHub) setHost(c *wsClient) (bool, int) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if c.closed {
		return false, 0
	}
	changed := !c.isHost
	c.isHost = true
	_, viewers := h.countsLocked(c.roomID)
	return changed, viewers
}

func (h *roomHub) sendDirect(c *wsClient, payload []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if c.closed {
		return
	}
	select {
	case c.send <- payload:
	default:
		h.unregisterLocked(c)
		_ = c.conn.Close()
	}
}

func (h *roomHub) broadcast(roomID string, payload []byte, exclude *wsClient) {
	h.mu.Lock()
	defer h.mu.Unlock()

	set := h.rooms[roomID]
	for c := range set {
		if c == exclude || c.closed {
			continue
		}
		select {
		case c.send <- payload:
		default:
			h.unregisterLocked(c)
			_ = c.conn.Close()
		}
	}
}

func (h *roomHub) closeAll() {
	h.mu.Lock()
	defer h.mu.Unlock()

	for _, set := range h.rooms {
		for c := range set {
			h.unregisterLocked(c)
			_ = c.conn.Close()
		}
	}
}

type wsStateMessage struct {
	Type        string `json:"type"`
	RoomID      string `json:"roomId"`
	Status      string `json:"status"`
	Seq         int64  `json:"seq"`
	UpdatedAt   int64  `json:"updatedAt"`
	ViewerCount int    `json:"viewerCount"`
}

type wsViewersMessage struct {
	Type        string `json:"type"`
	RoomID      string `json:"roomId"`
	ViewerCount int    `json:"viewerCount"`
}

type wsAckMessage struct {
	Type      string `json:"type"`
	OpID      int64  `json:"opId"`
	RoomID    string `json:"roomId"`
	Status    string `json:"status"`
	Seq       int64  `json:"seq"`
	UpdatedAt int64  `json:"updatedAt"`
}

type wsIncomingMessage struct {
	Type      string `json:"type"`
	HostToken string `json:"hostToken"`
	Status    string `json:"status"`
	OpID      int64  `json:"opId"`
}

// AppServer combines the HTTP API, static asset server, and WebSocket hub.
type AppServer struct {
	store             *RoomStore
	hub               *roomHub
	limiter           *ipRateLimiter
	staticFS          fs.FS
	indexHTML         []byte
	upgrader          websocket.Upgrader
	heartbeatInterval time.Duration
	pongWait          time.Duration
	cleanupInterval   time.Duration
	trustProxySetting *bool
	httpServer        *http.Server
	listener          net.Listener
	stopCh            chan struct{}
	stopOnce          sync.Once
}

func NewAppServer(cfg ServerConfig) (*AppServer, error) {
	store := cfg.Store
	if store == nil {
		store = NewRoomStore(DefaultRoomTTL, nil)
	}

	staticFS := cfg.StaticFS
	if staticFS == nil {
		sub, err := fs.Sub(embeddedPublic, "public")
		if err != nil {
			return nil, err
		}
		staticFS = sub
	}

	indexHTML, err := fs.ReadFile(staticFS, "index.html")
	if err != nil {
		return nil, err
	}

	heartbeat := cfg.HeartbeatInterval
	if heartbeat <= 0 {
		heartbeat = 15 * time.Second
	}

	cleanup := cfg.CleanupInterval
	if cleanup <= 0 {
		cleanup = 15 * time.Minute
	}

	rateMax := cfg.CreateRateLimitMax
	if rateMax <= 0 {
		rateMax = 20
	}

	rateWindow := cfg.CreateRateLimitWindow
	if rateWindow <= 0 {
		rateWindow = 60 * time.Second
	}

	s := &AppServer{
		store:             store,
		hub:               newRoomHub(),
		limiter:           newIPRateLimiter(rateMax, rateWindow),
		staticFS:          staticFS,
		indexHTML:         indexHTML,
		heartbeatInterval: heartbeat,
		pongWait:          heartbeat + 15*time.Second,
		cleanupInterval:   cleanup,
		trustProxySetting: cfg.TrustProxy,
		stopCh:            make(chan struct{}),
		upgrader: websocket.Upgrader{
			ReadBufferSize:  1024,
			WriteBufferSize: 1024,
			CheckOrigin: func(r *http.Request) bool {
				return true
			},
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/ws", s.handleWS)
	mux.HandleFunc("/api/rooms", s.handleRoomsCollection)
	mux.HandleFunc("/api/rooms/", s.handleRoomResource)
	mux.HandleFunc("/api/", s.handleAPINotFound)
	mux.HandleFunc("/r/", s.handleRoomPage)
	mux.Handle("/", s.handleStatic())

	s.httpServer = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       65 * time.Second,
	}

	go s.cleanupLoop()
	return s, nil
}

func (s *AppServer) cleanupLoop() {
	ticker := time.NewTicker(s.cleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			s.store.CleanupExpired(s.hub.activeCount)
		case <-s.stopCh:
			return
		}
	}
}

func (s *AppServer) ListenAndServe(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	s.listener = ln
	err = s.httpServer.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *AppServer) StartTestServer() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	s.listener = ln
	go func() {
		_ = s.httpServer.Serve(ln)
	}()
	return ln.Addr().String(), nil
}

func (s *AppServer) Shutdown(ctx context.Context) error {
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
	s.hub.closeAll()
	if s.httpServer != nil {
		return s.httpServer.Shutdown(ctx)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

func isTrustedProxyIP(host string) bool {
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

func (s *AppServer) clientIP(r *http.Request) string {
	remoteHost, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		remoteHost = r.RemoteAddr
	}

	shouldTrustForwarded := false
	if s.trustProxySetting != nil {
		shouldTrustForwarded = *s.trustProxySetting
	} else if os.Getenv("TRUST_PROXY") == "1" {
		shouldTrustForwarded = true
	} else {
		shouldTrustForwarded = isTrustedProxyIP(remoteHost)
	}

	if shouldTrustForwarded {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			parts := strings.Split(xff, ",")
			if len(parts) > 0 {
				first := strings.TrimSpace(parts[0])
				if first != "" {
					return first
				}
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			return xri
		}
	}

	if remoteHost == "" {
		return "unknown"
	}
	return remoteHost
}

func extractBearerToken(r *http.Request) string {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(header) < 7 {
		return ""
	}
	if !strings.EqualFold(header[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(header[7:])
}

func (s *AppServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *AppServer) handleRoomsCollection(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED")
		return
	}

	if !s.limiter.allow(s.clientIP(r)) {
		writeJSONError(w, http.StatusTooManyRequests, "RATE_LIMITED")
		return
	}

	created, err := s.store.CreateRoom()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "INTERNAL_ERROR")
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *AppServer) handleRoomResource(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/rooms/")
	rest = strings.TrimSuffix(rest, "/")
	if rest == "" {
		writeJSONError(w, http.StatusNotFound, "NOT_FOUND")
		return
	}

	parts := strings.Split(rest, "/")
	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED")
			return
		}
		roomID := NormalizeRoomID(parts[0])
		active, viewers := s.hub.counts(roomID)
		snapshot, ok := s.store.GetSnapshot(roomID, viewers, active)
		if !ok {
			writeJSONError(w, http.StatusNotFound, "ROOM_NOT_FOUND")
			return
		}
		writeJSON(w, http.StatusOK, snapshot)
		return
	}

	if len(parts) == 2 && parts[1] == "state" {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED")
			return
		}
		roomID := NormalizeRoomID(parts[0])
		r.Body = http.MaxBytesReader(w, r.Body, defaultMaxJSONBody)
		var body struct {
			Status string `json:"status"`
		}
		dec := json.NewDecoder(r.Body)
		if err := dec.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			if strings.Contains(err.Error(), "http: request body too large") {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE")
				return
			}
			writeJSONError(w, http.StatusBadRequest, "INVALID_JSON")
			return
		}

		active, _ := s.hub.counts(roomID)
		update, ok, code, httpStatus := s.store.UpdateStatus(
			roomID,
			extractBearerToken(r),
			body.Status,
			active,
		)
		if !ok {
			writeJSONError(w, httpStatus, code)
			return
		}

		_, viewers := s.hub.counts(update.RoomID)
		if payload, err := json.Marshal(wsStateMessage{
			Type:        "state",
			RoomID:      update.RoomID,
			Status:      update.Status,
			Seq:         update.Seq,
			UpdatedAt:   update.UpdatedAt,
			ViewerCount: viewers,
		}); err == nil {
			s.hub.broadcast(update.RoomID, payload, nil)
		}

		writeJSON(w, http.StatusOK, RoomSnapshot{
			RoomID:      update.RoomID,
			Status:      update.Status,
			Seq:         update.Seq,
			UpdatedAt:   update.UpdatedAt,
			ViewerCount: viewers,
		})
		return
	}

	writeJSONError(w, http.StatusNotFound, "NOT_FOUND")
}

func (s *AppServer) handleAPINotFound(w http.ResponseWriter, _ *http.Request) {
	writeJSONError(w, http.StatusNotFound, "NOT_FOUND")
}

func (s *AppServer) handleRoomPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(s.indexHTML)
	}
}

func (s *AppServer) handleStatic() http.Handler {
	fileServer := http.FileServer(http.FS(s.staticFS))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || strings.HasSuffix(r.URL.Path, ".html") {
			w.Header().Set("Cache-Control", "no-cache")
		} else {
			w.Header().Set("Cache-Control", "public, max-age=60")
		}
		fileServer.ServeHTTP(w, r)
	})
}

func (s *AppServer) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	roomID := NormalizeRoomID(r.URL.Query().Get("room"))
	active, viewers := s.hub.counts(roomID)
	snapshot, ok := s.store.GetSnapshot(roomID, viewers, active)
	if !ok {
		errPayload, _ := json.Marshal(map[string]string{
			"type":    "error",
			"code":    "ROOM_NOT_FOUND",
			"message": "Room not found",
		})
		_ = conn.SetWriteDeadline(time.Now().Add(defaultWriteWait))
		_ = conn.WriteMessage(websocket.TextMessage, errPayload)
		_ = conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(4004, "Room not found"),
			time.Now().Add(2*time.Second),
		)
		_ = conn.Close()
		return
	}

	client := &wsClient{
		hub:    s.hub,
		conn:   conn,
		roomID: snapshot.RoomID,
		send:   make(chan []byte, 32),
	}

	_, viewerCount := s.hub.register(client)
	snapshot.ViewerCount = viewerCount

	if statePayload, err := json.Marshal(wsStateMessage{
		Type:        "state",
		RoomID:      snapshot.RoomID,
		Status:      snapshot.Status,
		Seq:         snapshot.Seq,
		UpdatedAt:   snapshot.UpdatedAt,
		ViewerCount: snapshot.ViewerCount,
	}); err == nil {
		s.hub.sendDirect(client, statePayload)
	}

	if viewersPayload, err := json.Marshal(wsViewersMessage{
		Type:        "viewers",
		RoomID:      snapshot.RoomID,
		ViewerCount: viewerCount,
	}); err == nil {
		s.hub.broadcast(snapshot.RoomID, viewersPayload, client)
	}

	go s.writePump(client)
	s.readPump(client)
}

func (s *AppServer) writePump(c *wsClient) {
	ticker := time.NewTicker(s.heartbeatInterval)
	defer func() {
		ticker.Stop()
		_ = c.conn.Close()
	}()

	for {
		select {
		case msg, ok := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(defaultWriteWait))
			if !ok {
				_ = c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(defaultWriteWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (s *AppServer) readPump(c *wsClient) {
	defer func() {
		removed, viewerCount := s.hub.unregister(c)
		if removed && s.hub.activeCount(c.roomID) > 0 {
			if payload, err := json.Marshal(wsViewersMessage{
				Type:        "viewers",
				RoomID:      c.roomID,
				ViewerCount: viewerCount,
			}); err == nil {
				s.hub.broadcast(c.roomID, payload, nil)
			}
		}
		_ = c.conn.Close()
	}()

	c.conn.SetReadLimit(defaultMaxMessageSize)
	_ = c.conn.SetReadDeadline(time.Now().Add(s.pongWait))
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(s.pongWait))
	})

	for {
		_, raw, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		_ = c.conn.SetReadDeadline(time.Now().Add(s.pongWait))

		var msg wsIncomingMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}

		switch msg.Type {
		case "ping":
			active, viewers := s.hub.counts(c.roomID)
			snapshot, ok := s.store.GetSnapshot(c.roomID, viewers, active)
			if !ok {
				if errPayload, err := json.Marshal(map[string]string{
					"type":    "error",
					"code":    "ROOM_NOT_FOUND",
					"message": "Room not found",
				}); err == nil {
					s.hub.sendDirect(c, errPayload)
				}
				return
			}
			if pongPayload, err := json.Marshal(wsStateMessage{
				Type:        "pong",
				RoomID:      snapshot.RoomID,
				Status:      snapshot.Status,
				Seq:         snapshot.Seq,
				UpdatedAt:   snapshot.UpdatedAt,
				ViewerCount: snapshot.ViewerCount,
			}); err == nil {
				s.hub.sendDirect(c, pongPayload)
			}

		case "host_auth":
			active, _ := s.hub.counts(c.roomID)
			ok, _, _ := s.store.VerifyHostToken(c.roomID, msg.HostToken, active)
			if authPayload, err := json.Marshal(map[string]interface{}{
				"type": "host_auth_result",
				"ok":   ok,
			}); err == nil {
				s.hub.sendDirect(c, authPayload)
			}
			if ok {
				if changed, viewers := s.hub.setHost(c); changed {
					if viewersPayload, err := json.Marshal(wsViewersMessage{
						Type:        "viewers",
						RoomID:      c.roomID,
						ViewerCount: viewers,
					}); err == nil {
						s.hub.broadcast(c.roomID, viewersPayload, nil)
					}
				}
			}

		case "set_status":
			active, _ := s.hub.counts(c.roomID)
			update, ok, code, _ := s.store.UpdateStatus(c.roomID, msg.HostToken, msg.Status, active)
			if !ok {
				if errPayload, err := json.Marshal(map[string]interface{}{
					"type": "error",
					"code": code,
					"opId": msg.OpID,
				}); err == nil {
					s.hub.sendDirect(c, errPayload)
				}
				if code == "ROOM_NOT_FOUND" {
					return
				}
				continue
			}

			_, viewers := s.hub.setHost(c)
			if statePayload, err := json.Marshal(wsStateMessage{
				Type:        "state",
				RoomID:      update.RoomID,
				Status:      update.Status,
				Seq:         update.Seq,
				UpdatedAt:   update.UpdatedAt,
				ViewerCount: viewers,
			}); err == nil {
				s.hub.broadcast(update.RoomID, statePayload, nil)
			}

			if msg.OpID > 0 {
				if ackPayload, err := json.Marshal(wsAckMessage{
					Type:      "ack",
					OpID:      msg.OpID,
					RoomID:    update.RoomID,
					Status:    update.Status,
					Seq:       update.Seq,
					UpdatedAt: update.UpdatedAt,
				}); err == nil {
					s.hub.sendDirect(c, ackPayload)
				}
			}
		}
	}
}
