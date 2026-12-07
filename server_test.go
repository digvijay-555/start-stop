package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type testWSClient struct {
	conn   *websocket.Conn
	msgs   chan map[string]interface{}
	closed chan int
}

func dialTestWS(t *testing.T, wsURL string) *testWSClient {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws %s failed: %v", wsURL, err)
	}

	c := &testWSClient{
		conn:   conn,
		msgs:   make(chan map[string]interface{}, 32),
		closed: make(chan int, 1),
	}

	go func() {
		defer close(c.msgs)
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				if closeErr, ok := err.(*websocket.CloseError); ok {
					c.closed <- closeErr.Code
				} else {
					c.closed <- -1
				}
				return
			}
			var msg map[string]interface{}
			if json.Unmarshal(raw, &msg) == nil {
				c.msgs <- msg
			}
		}
	}()

	t.Cleanup(func() {
		_ = conn.Close()
	})

	return c
}

func (c *testWSClient) nextMatching(t *testing.T, timeout time.Duration, match func(map[string]interface{}) bool) map[string]interface{} {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case msg, ok := <-c.msgs:
			if !ok {
				t.Fatal("websocket closed before expected message arrived")
			}
			if match(msg) {
				return msg
			}
		case <-deadline:
			t.Fatal("timed out waiting for matching websocket message")
		}
	}
}

func (c *testWSClient) expectNoMatch(t *testing.T, timeout time.Duration, match func(map[string]interface{}) bool) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case msg, ok := <-c.msgs:
			if !ok {
				return
			}
			if match(msg) {
				t.Fatalf("received unexpected matching message: %+v", msg)
			}
		case <-deadline:
			return
		}
	}
}

func TestServerLifecycleAndWebSocketFastPath(t *testing.T) {
	srv, err := NewAppServer(ServerConfig{
		HeartbeatInterval:  30 * time.Second,
		CleanupInterval:    time.Minute,
		CreateRateLimitMax: 10,
	})
	if err != nil {
		t.Fatalf("NewAppServer failed: %v", err)
	}

	addr, err := srv.StartTestServer()
	if err != nil {
		t.Fatalf("StartTestServer failed: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	baseHTTP := "http://" + addr
	baseWS := "ws://" + addr + "/ws"

	// Health check
	healthResp, err := http.Get(baseHTTP + "/healthz")
	if err != nil || healthResp.StatusCode != 200 {
		t.Fatalf("expected 200 /healthz, err=%v resp=%v", err, healthResp)
	}
	_ = healthResp.Body.Close()

	// Create two rooms
	createRoom := func() CreateRoomResult {
		resp, err := http.Post(baseHTTP+"/api/rooms", "application/json", nil)
		if err != nil {
			t.Fatalf("POST /api/rooms failed: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 201 {
			t.Fatalf("expected 201, got %d", resp.StatusCode)
		}
		var out CreateRoomResult
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode CreateRoomResult: %v", err)
		}
		return out
	}

	roomA := createRoom()
	roomB := createRoom()

	// Room HTML page renders
	pageResp, err := http.Get(baseHTTP + "/r/" + roomA.RoomID)
	if err != nil || pageResp.StatusCode != 200 {
		t.Fatalf("expected 200 /r/%s, err=%v", roomA.RoomID, err)
	}
	_ = pageResp.Body.Close()

	// Public GET snapshot hides hostToken
	getResp, err := http.Get(baseHTTP + "/api/rooms/" + roomA.RoomID)
	if err != nil || getResp.StatusCode != 200 {
		t.Fatalf("expected 200 GET room, err=%v", err)
	}
	var snap map[string]interface{}
	_ = json.NewDecoder(getResp.Body).Decode(&snap)
	_ = getResp.Body.Close()
	if _, hasToken := snap["hostToken"]; hasToken {
		t.Fatal("GET room must never expose hostToken")
	}

	// Unknown room returns 404
	missingResp, err := http.Get(baseHTTP + "/api/rooms/ZZZZZZ")
	if err != nil || missingResp.StatusCode != 404 {
		t.Fatalf("expected 404 for unknown room, err=%v", err)
	}
	_ = missingResp.Body.Close()

	// Unauthorized HTTP POST fails
	unauthReq, _ := http.NewRequest(http.MethodPost, baseHTTP+"/api/rooms/"+roomA.RoomID+"/state", strings.NewReader(`{"status":"START"}`))
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	if err != nil || unauthResp.StatusCode != 401 {
		t.Fatalf("expected 401, got %v err=%v", unauthResp, err)
	}
	_ = unauthResp.Body.Close()

	badReq, _ := http.NewRequest(http.MethodPost, baseHTTP+"/api/rooms/"+roomA.RoomID+"/state", strings.NewReader(`{"status":"START"}`))
	badReq.Header.Set("Content-Type", "application/json")
	badReq.Header.Set("Authorization", "Bearer "+roomB.HostToken)
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil || badResp.StatusCode != 403 {
		t.Fatalf("expected 403, got %v err=%v", badResp, err)
	}
	_ = badResp.Body.Close()

	// Connect Host + 2 Viewers in Room A, and 1 Viewer in Room B
	hostWS := dialTestWS(t, baseWS+"?room="+roomA.RoomID)
	hostInit := hostWS.nextMatching(t, 2*time.Second, func(m map[string]interface{}) bool { return m["type"] == "state" })
	if hostInit["status"] != StatusStop || int64(hostInit["seq"].(float64)) != 1 {
		t.Fatalf("unexpected host init: %+v", hostInit)
	}

	_ = hostWS.conn.WriteJSON(map[string]interface{}{
		"type":      "host_auth",
		"hostToken": roomA.HostToken,
	})
	authAck := hostWS.nextMatching(t, 2*time.Second, func(m map[string]interface{}) bool { return m["type"] == "host_auth_result" })
	if authAck["ok"] != true {
		t.Fatalf("expected host_auth ok=true, got %+v", authAck)
	}

	viewerA1 := dialTestWS(t, baseWS+"?room="+roomA.RoomID)
	viewerA2 := dialTestWS(t, baseWS+"?room="+roomA.RoomID)
	viewerB1 := dialTestWS(t, baseWS+"?room="+roomB.RoomID)

	viewerA1.nextMatching(t, 2*time.Second, func(m map[string]interface{}) bool { return m["type"] == "state" })
	viewerA2.nextMatching(t, 2*time.Second, func(m map[string]interface{}) bool { return m["type"] == "state" })
	viewerB1.nextMatching(t, 2*time.Second, func(m map[string]interface{}) bool { return m["type"] == "state" })

	hostWS.nextMatching(t, 2*time.Second, func(m map[string]interface{}) bool {
		return m["type"] == "viewers" && int(m["viewerCount"].(float64)) == 2
	})

	// Viewer cannot mutate status over WS
	_ = viewerA1.conn.WriteJSON(map[string]interface{}{
		"type":      "set_status",
		"hostToken": "fake-token",
		"status":    StatusStart,
		"opId":      99,
	})
	errFrame := viewerA1.nextMatching(t, 2*time.Second, func(m map[string]interface{}) bool { return m["type"] == "error" })
	if errFrame["code"] != "FORBIDDEN" {
		t.Fatalf("expected FORBIDDEN for viewer set_status, got %+v", errFrame)
	}

	// Host flips status to START directly via WebSocket fast path
	_ = hostWS.conn.WriteJSON(map[string]interface{}{
		"type":      "set_status",
		"hostToken": roomA.HostToken,
		"status":    StatusStart,
		"opId":      1,
	})

	ackMsg := hostWS.nextMatching(t, 2*time.Second, func(m map[string]interface{}) bool { return m["type"] == "ack" })
	if int64(ackMsg["opId"].(float64)) != 1 || int64(ackMsg["seq"].(float64)) != 2 || ackMsg["status"] != StatusStart {
		t.Fatalf("unexpected ack: %+v", ackMsg)
	}

	msgA1 := viewerA1.nextMatching(t, 2*time.Second, func(m map[string]interface{}) bool {
		return m["type"] == "state" && int64(m["seq"].(float64)) == 2
	})
	msgA2 := viewerA2.nextMatching(t, 2*time.Second, func(m map[string]interface{}) bool {
		return m["type"] == "state" && int64(m["seq"].(float64)) == 2
	})
	if msgA1["status"] != StatusStart || msgA2["status"] != StatusStart {
		t.Fatalf("expected START on viewers, got %+v / %+v", msgA1, msgA2)
	}

	// Room B remains isolated
	viewerB1.expectNoMatch(t, 150*time.Millisecond, func(m map[string]interface{}) bool {
		seq, ok := m["seq"].(float64)
		return ok && int64(seq) == 2
	})

	// Host flips back to STOP via HTTP POST fallback
	stopReq, _ := http.NewRequest(http.MethodPost, baseHTTP+"/api/rooms/"+roomA.RoomID+"/state", bytes.NewBufferString(`{"status":"STOP"}`))
	stopReq.Header.Set("Content-Type", "application/json")
	stopReq.Header.Set("Authorization", "Bearer "+roomA.HostToken)
	stopResp, err := http.DefaultClient.Do(stopReq)
	if err != nil || stopResp.StatusCode != 200 {
		t.Fatalf("expected 200 STOP update, got %v err=%v", stopResp, err)
	}
	_ = stopResp.Body.Close()

	msgStop := viewerA1.nextMatching(t, 2*time.Second, func(m map[string]interface{}) bool {
		return m["type"] == "state" && int64(m["seq"].(float64)) == 3
	})
	if msgStop["status"] != StatusStop {
		t.Fatalf("expected STOP on viewer, got %+v", msgStop)
	}

	// Application-level ping returns pong with current snapshot
	_ = viewerA1.conn.WriteJSON(map[string]string{"type": "ping"})
	pong := viewerA1.nextMatching(t, 2*time.Second, func(m map[string]interface{}) bool { return m["type"] == "pong" })
	if pong["status"] != StatusStop || int64(pong["seq"].(float64)) != 3 || int(pong["viewerCount"].(float64)) != 2 {
		t.Fatalf("unexpected pong payload: %+v", pong)
	}

	// Unknown room over WS gets error + 4004 close
	badWS := dialTestWS(t, baseWS+"?room=ZZZZZZ")
	badErr := badWS.nextMatching(t, 2*time.Second, func(m map[string]interface{}) bool { return m["type"] == "error" })
	if badErr["code"] != "ROOM_NOT_FOUND" {
		t.Fatalf("expected ROOM_NOT_FOUND, got %+v", badErr)
	}
	select {
	case code := <-badWS.closed:
		if code != 4004 {
			t.Fatalf("expected close code 4004, got %d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for 4004 close")
	}
}

func TestServerRateLimitAndMalformedJSON(t *testing.T) {
	srv, err := NewAppServer(ServerConfig{
		HeartbeatInterval:     30 * time.Second,
		CleanupInterval:       time.Minute,
		CreateRateLimitMax:    2,
		CreateRateLimitWindow: time.Minute,
	})
	if err != nil {
		t.Fatalf("NewAppServer failed: %v", err)
	}

	addr, err := srv.StartTestServer()
	if err != nil {
		t.Fatalf("StartTestServer failed: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	baseHTTP := "http://" + addr

	r1, err := http.Post(baseHTTP+"/api/rooms", "application/json", nil)
	if err != nil || r1.StatusCode != 201 {
		t.Fatalf("expected r1=201, got %v err=%v", r1, err)
	}
	var created CreateRoomResult
	_ = json.NewDecoder(r1.Body).Decode(&created)
	_ = r1.Body.Close()

	r2, err := http.Post(baseHTTP+"/api/rooms", "application/json", nil)
	if err != nil || r2.StatusCode != 201 {
		t.Fatalf("expected r2=201, got %v err=%v", r2, err)
	}
	_ = r2.Body.Close()

	r3, err := http.Post(baseHTTP+"/api/rooms", "application/json", nil)
	if err != nil || r3.StatusCode != 429 {
		t.Fatalf("expected r3=429, got %v err=%v", r3, err)
	}
	_ = r3.Body.Close()

	badReq, _ := http.NewRequest(http.MethodPost, baseHTTP+"/api/rooms/"+created.RoomID+"/state", strings.NewReader("{bad json"))
	badReq.Header.Set("Content-Type", "application/json")
	badReq.Header.Set("Authorization", "Bearer "+created.HostToken)
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil || badResp.StatusCode != 400 {
		t.Fatalf("expected 400 INVALID_JSON, got %v err=%v", badResp, err)
	}
	_ = badResp.Body.Close()
}
