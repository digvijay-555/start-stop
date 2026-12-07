package main

import (
	"testing"
	"time"
)

func TestNormalizeAndValidateRoomID(t *testing.T) {
	if got := NormalizeRoomID(" 7k9p2m "); got != "7K9P2M" {
		t.Fatalf("expected 7K9P2M, got %q", got)
	}
	if !IsValidRoomID("7K9P2M") {
		t.Fatal("expected 7K9P2M to be valid")
	}
	if IsValidRoomID("0O1IL2") {
		t.Fatal("expected ambiguous characters 0/O/1/I/L to be rejected")
	}
	if IsValidRoomID("SHORT") {
		t.Fatal("expected short room ID to be rejected")
	}
}

func TestCreateRoomAndSnapshot(t *testing.T) {
	now := time.UnixMilli(1000)
	store := NewRoomStore(DefaultRoomTTL, func() time.Time { return now })

	created, err := store.CreateRoom()
	if err != nil {
		t.Fatalf("CreateRoom error: %v", err)
	}
	if len(created.RoomID) != RoomIDLength || !IsValidRoomID(created.RoomID) {
		t.Fatalf("invalid roomId: %q", created.RoomID)
	}
	if len(created.HostToken) < 16 {
		t.Fatalf("hostToken too short: %q", created.HostToken)
	}
	if created.Status != StatusStop || created.Seq != 1 || created.UpdatedAt != 1000 {
		t.Fatalf("unexpected initial state: %+v", created)
	}

	snap, ok := store.GetSnapshot(created.RoomID, 4, 5)
	if !ok {
		t.Fatal("expected room snapshot to exist")
	}
	if snap.RoomID != created.RoomID || snap.Status != StatusStop || snap.Seq != 1 || snap.ViewerCount != 4 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
}

func TestUpdateStatusAuthAndTransitions(t *testing.T) {
	now := time.UnixMilli(5000)
	store := NewRoomStore(DefaultRoomTTL, func() time.Time { return now })
	created, err := store.CreateRoom()
	if err != nil {
		t.Fatalf("CreateRoom error: %v", err)
	}

	if _, ok, code, status := store.UpdateStatus(created.RoomID, "", StatusStart, 0); ok || code != "UNAUTHORIZED" || status != 401 {
		t.Fatalf("expected 401 UNAUTHORIZED, got ok=%v code=%s status=%d", ok, code, status)
	}
	if _, ok, code, status := store.UpdateStatus(created.RoomID, "wrong", StatusStart, 0); ok || code != "FORBIDDEN" || status != 403 {
		t.Fatalf("expected 403 FORBIDDEN, got ok=%v code=%s status=%d", ok, code, status)
	}
	if _, ok, code, status := store.UpdateStatus(created.RoomID, created.HostToken, "PAUSE", 0); ok || code != "INVALID_STATUS" || status != 400 {
		t.Fatalf("expected 400 INVALID_STATUS, got ok=%v code=%s status=%d", ok, code, status)
	}
	if _, ok, code, status := store.UpdateStatus("ZZZZZZ", created.HostToken, StatusStart, 0); ok || code != "ROOM_NOT_FOUND" || status != 404 {
		t.Fatalf("expected 404 ROOM_NOT_FOUND, got ok=%v code=%s status=%d", ok, code, status)
	}

	now = time.UnixMilli(6500)
	upd1, ok, code, _ := store.UpdateStatus(" "+created.RoomID+" ", created.HostToken, StatusStart, 0)
	if !ok || code != "" {
		t.Fatalf("expected START update to succeed, got code=%s", code)
	}
	if upd1.Status != StatusStart || upd1.Seq != 2 || upd1.UpdatedAt != 6500 {
		t.Fatalf("unexpected START update: %+v", upd1)
	}

	now = time.UnixMilli(7000)
	upd2, ok, code, _ := store.UpdateStatus(created.RoomID, created.HostToken, StatusStop, 0)
	if !ok || code != "" {
		t.Fatalf("expected STOP update to succeed, got code=%s", code)
	}
	if upd2.Status != StatusStop || upd2.Seq != 3 || upd2.UpdatedAt != 7000 {
		t.Fatalf("unexpected STOP update: %+v", upd2)
	}
}

func TestTTLExpirationAndActiveProtection(t *testing.T) {
	now := time.UnixMilli(10_000)
	store := NewRoomStore(time.Second, func() time.Time { return now })

	activeRoom, _ := store.CreateRoom()
	idleRoom, _ := store.CreateRoom()

	now = time.UnixMilli(12_000)
	if _, ok := store.GetSnapshot(activeRoom.RoomID, 1, 1); !ok {
		t.Fatal("expected active room to be kept while connections > 0")
	}
	if _, ok := store.GetSnapshot(idleRoom.RoomID, 0, 0); ok {
		t.Fatal("expected idle expired room to be removed")
	}

	now = time.UnixMilli(15_000)
	if deleted := store.CleanupExpired(func(id string) int {
		if id == activeRoom.RoomID {
			return 1
		}
		return 0
	}); deleted != 0 {
		t.Fatalf("expected 0 deleted while active, got %d", deleted)
	}

	if deleted := store.CleanupExpired(func(string) int { return 0 }); deleted != 1 {
		t.Fatalf("expected 1 deleted once idle, got %d", deleted)
	}
	if store.Size() != 0 {
		t.Fatalf("expected store size 0, got %d", store.Size())
	}
}
