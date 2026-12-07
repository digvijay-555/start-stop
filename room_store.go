package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"time"
)

const (
	RoomIDAlphabet = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"
	RoomIDLength   = 6
	DefaultRoomTTL = 24 * time.Hour
	StatusStart    = "START"
	StatusStop     = "STOP"
)

type Room struct {
	RoomID        string
	hostTokenHash [32]byte
	Status        string
	Seq           int64
	CreatedAt     int64
	UpdatedAt     int64
	LastActiveAt  int64
}

type CreateRoomResult struct {
	RoomID    string `json:"roomId"`
	HostToken string `json:"hostToken"`
	Status    string `json:"status"`
	Seq       int64  `json:"seq"`
	UpdatedAt int64  `json:"updatedAt"`
}

type RoomSnapshot struct {
	RoomID      string `json:"roomId"`
	Status      string `json:"status"`
	Seq         int64  `json:"seq"`
	UpdatedAt   int64  `json:"updatedAt"`
	ViewerCount int    `json:"viewerCount"`
}

type StateUpdate struct {
	RoomID    string `json:"roomId"`
	Status    string `json:"status"`
	Seq       int64  `json:"seq"`
	UpdatedAt int64  `json:"updatedAt"`
}

// NormalizeRoomID trims whitespace and uppercases a room code.
func NormalizeRoomID(raw string) string {
	return strings.ToUpper(strings.TrimSpace(raw))
}

// IsValidRoomID validates that a normalized room ID matches the 6-char alphabet.
func IsValidRoomID(roomID string) bool {
	if len(roomID) != RoomIDLength {
		return false
	}
	for i := 0; i < len(roomID); i++ {
		if strings.IndexByte(RoomIDAlphabet, roomID[i]) == -1 {
			return false
		}
	}
	return true
}

func hashToken(token string) [32]byte {
	return sha256.Sum256([]byte(token))
}

func generateRoomID() (string, error) {
	var raw [RoomIDLength]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	var buf [RoomIDLength]byte
	// len(RoomIDAlphabet) == 32, so masking with 31 is uniformly distributed.
	for i := 0; i < RoomIDLength; i++ {
		buf[i] = RoomIDAlphabet[raw[i]&31]
	}
	return string(buf[:]), nil
}

func generateHostToken() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

// RoomStore provides thread-safe in-memory storage for Start/Stop rooms.
type RoomStore struct {
	mu    sync.Mutex
	ttl   time.Duration
	now   func() time.Time
	rooms map[string]*Room
}

// NewRoomStore creates a RoomStore with an optional inactivity TTL and clock.
func NewRoomStore(ttl time.Duration, now func() time.Time) *RoomStore {
	if ttl <= 0 {
		ttl = DefaultRoomTTL
	}
	if now == nil {
		now = time.Now
	}
	return &RoomStore{
		ttl:   ttl,
		now:   now,
		rooms: make(map[string]*Room),
	}
}

func (s *RoomStore) Size() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rooms)
}

func (s *RoomStore) isExpired(room *Room, nowMs int64) bool {
	return nowMs-room.LastActiveAt > s.ttl.Milliseconds()
}

func (s *RoomStore) getActiveRoomLocked(rawRoomID string, activeConnections int, nowMs int64) *Room {
	roomID := NormalizeRoomID(rawRoomID)
	if !IsValidRoomID(roomID) {
		return nil
	}
	room, ok := s.rooms[roomID]
	if !ok {
		return nil
	}
	if activeConnections == 0 && s.isExpired(room, nowMs) {
		delete(s.rooms, roomID)
		return nil
	}
	return room
}

// CreateRoom allocates a new room defaulting to STOP and returns its one-time host token.
func (s *RoomStore) CreateRoom() (CreateRoomResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var roomID string
	for attempt := 0; attempt < 32; attempt++ {
		candidate, err := generateRoomID()
		if err != nil {
			return CreateRoomResult{}, err
		}
		if _, exists := s.rooms[candidate]; !exists {
			roomID = candidate
			break
		}
	}
	if roomID == "" {
		return CreateRoomResult{}, errors.New("failed to allocate unique room ID")
	}

	hostToken, err := generateHostToken()
	if err != nil {
		return CreateRoomResult{}, err
	}

	nowMs := s.now().UnixMilli()
	room := &Room{
		RoomID:        roomID,
		hostTokenHash: hashToken(hostToken),
		Status:        StatusStop,
		Seq:           1,
		CreatedAt:     nowMs,
		UpdatedAt:     nowMs,
		LastActiveAt:  nowMs,
	}
	s.rooms[roomID] = room

	return CreateRoomResult{
		RoomID:    room.RoomID,
		HostToken: hostToken,
		Status:    room.Status,
		Seq:       room.Seq,
		UpdatedAt: room.UpdatedAt,
	}, nil
}

// GetSnapshot returns the public room state (never exposing host credentials).
func (s *RoomStore) GetSnapshot(rawRoomID string, viewerCount int, activeConnections int) (RoomSnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	nowMs := s.now().UnixMilli()
	room := s.getActiveRoomLocked(rawRoomID, activeConnections, nowMs)
	if room == nil {
		return RoomSnapshot{}, false
	}

	room.LastActiveAt = nowMs
	return RoomSnapshot{
		RoomID:      room.RoomID,
		Status:      room.Status,
		Seq:         room.Seq,
		UpdatedAt:   room.UpdatedAt,
		ViewerCount: viewerCount,
	}, true
}

// VerifyHostToken validates the room and compares the host token in constant time.
func (s *RoomStore) VerifyHostToken(rawRoomID, candidateToken string, activeConnections int) (bool, string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	nowMs := s.now().UnixMilli()
	room := s.getActiveRoomLocked(rawRoomID, activeConnections, nowMs)
	if room == nil {
		return false, "ROOM_NOT_FOUND", 404
	}
	if candidateToken == "" {
		return false, "UNAUTHORIZED", 401
	}

	candidateHash := hashToken(candidateToken)
	if subtle.ConstantTimeCompare(candidateHash[:], room.hostTokenHash[:]) != 1 {
		return false, "FORBIDDEN", 403
	}
	return true, "", 200
}

// UpdateStatus validates host authentication and transitions room status monotonically.
func (s *RoomStore) UpdateStatus(rawRoomID, candidateToken, nextStatus string, activeConnections int) (StateUpdate, bool, string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	nowMs := s.now().UnixMilli()
	room := s.getActiveRoomLocked(rawRoomID, activeConnections, nowMs)
	if room == nil {
		return StateUpdate{}, false, "ROOM_NOT_FOUND", 404
	}
	if candidateToken == "" {
		return StateUpdate{}, false, "UNAUTHORIZED", 401
	}

	candidateHash := hashToken(candidateToken)
	if subtle.ConstantTimeCompare(candidateHash[:], room.hostTokenHash[:]) != 1 {
		return StateUpdate{}, false, "FORBIDDEN", 403
	}

	if nextStatus != StatusStart && nextStatus != StatusStop {
		return StateUpdate{}, false, "INVALID_STATUS", 400
	}

	room.Status = nextStatus
	room.Seq++
	room.UpdatedAt = nowMs
	room.LastActiveAt = nowMs

	return StateUpdate{
		RoomID:    room.RoomID,
		Status:    room.Status,
		Seq:       room.Seq,
		UpdatedAt: room.UpdatedAt,
	}, true, "", 200
}

// CleanupExpired deletes expired rooms that have zero active connections.
func (s *RoomStore) CleanupExpired(getActiveConnections func(roomID string) int) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	nowMs := s.now().UnixMilli()
	deleted := 0
	for roomID, room := range s.rooms {
		active := 0
		if getActiveConnections != nil {
			active = getActiveConnections(roomID)
		}
		if active == 0 && s.isExpired(room, nowMs) {
			delete(s.rooms, roomID)
			deleted++
		}
	}
	return deleted
}
