package unifi

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// UA-Hub sends a keepalive message every ~5s, but its pongs never extended our
// read deadline, so readLoop used to drop a healthy connection every 40s. Any
// inbound message must keep the connection open, and a silent one must still
// be dropped.
func TestReadLoop_Liveness(t *testing.T) {
	origInterval, origPong := wsPingInterval, wsPongTimeout
	wsPingInterval, wsPongTimeout = 200*time.Millisecond, 100*time.Millisecond
	defer func() { wsPingInterval, wsPongTimeout = origInterval, origPong }()
	window := wsPingInterval + wsPongTimeout

	tests := []struct {
		name       string
		sendEvery  time.Duration // 0 = server never sends anything
		wantClosed bool
	}{
		{"messages without pongs keep it open", 30 * time.Millisecond, false},
		{"silent connection is dropped", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upgrader := websocket.Upgrader{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Errorf("upgrade: %v", err)
					return
				}
				defer conn.Close()
				// Never reading means pings go unanswered: no pongs.
				if tt.sendEvery == 0 {
					time.Sleep(4 * window)
					return
				}
				for {
					if err := conn.WriteMessage(websocket.TextMessage, []byte("keepalive")); err != nil {
						return
					}
					time.Sleep(tt.sendEvery)
				}
			}))
			defer srv.Close()

			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
			conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			c := NewClient(wsURL, srv.URL, "test-token", 0, "",
				slog.New(slog.NewTextHandler(io.Discard, nil)))

			done := make(chan struct{})
			go func() {
				defer close(done)
				c.readLoop(context.Background(), conn)
			}()

			closed := false
			select {
			case <-done:
				closed = true
			case <-time.After(3 * window):
			}
			if closed != tt.wantClosed {
				t.Errorf("connection dropped = %v, want %v", closed, tt.wantClosed)
			}
			conn.Close()
			<-done
		})
	}
}
