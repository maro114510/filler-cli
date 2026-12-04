package amivoice

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// streamServer answers one streaming session over a real WebSocket connection
// so the dialer is exercised, not only the protocol code.
type streamServer struct {
	authorization string
	startCommand  string
	audio         []byte
	ended         bool
	// done is closed when the handler has read the end command and answered
	// it, so the test asserts on recorded state only after it is complete.
	done chan struct{}
}

func (s *streamServer) handler(t *testing.T, rejectStart bool) http.HandlerFunc {
	t.Helper()

	s.done = make(chan struct{})
	return func(w http.ResponseWriter, r *http.Request) {
		defer close(s.done)

		s.authorization = r.Header.Get("Authorization")

		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("Accept: %v", err)
			return
		}
		// CloseNow skips the closing handshake: the client closes its own side,
		// and a graceful close here would wait seconds for an answer.
		defer func() { _ = conn.CloseNow() }()

		ctx := r.Context()
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Errorf("server read of the start command: %v", err)
			return
		}
		s.startCommand = string(data)

		if rejectStart {
			_ = conn.Write(ctx, websocket.MessageText, []byte("s invalid authorization"))
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte("s"))

		_, data, err = conn.Read(ctx)
		if err != nil {
			t.Errorf("server read of the audio frame: %v", err)
			return
		}
		s.audio = data

		_, data, err = conn.Read(ctx)
		if err != nil {
			t.Errorf("server read of the end command: %v", err)
			return
		}
		s.ended = string(data) == "e"

		for _, line := range []string{
			"S 6200",
			"C",
			"A " + streamFinalJSON,
			"e",
		} {
			if err := conn.Write(ctx, websocket.MessageText, []byte(line)); err != nil {
				t.Errorf("server write of %q: %v", line, err)
				return
			}
		}
	}
}

func wsURL(t *testing.T, ts *httptest.Server) string {
	t.Helper()

	return "ws" + strings.TrimPrefix(ts.URL, "http")
}

func TestDialStream(t *testing.T) {
	t.Parallel()

	server := &streamServer{}
	ts := httptest.NewServer(server.handler(t, false))
	t.Cleanup(ts.Close)

	session, err := dialStream(context.Background(), wsURL(t, ts), StreamOptions{
		AudioFormat: "16k",
		Engine:      "-a-general",
		APIKey:      "test-api-key",
	})
	if err != nil {
		t.Fatalf("dialStream: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	audio := []byte{0x10, 0x20, 0x30}
	if err := session.SendAudio(context.Background(), audio); err != nil {
		t.Fatalf("SendAudio: %v", err)
	}
	if err := session.End(context.Background()); err != nil {
		t.Fatalf("End: %v", err)
	}

	select {
	case <-server.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the server did not finish the session")
	}

	if server.authorization != "Bearer test-api-key" {
		t.Errorf("Authorization = %q, want the API key in a bearer header", server.authorization)
	}
	if strings.Contains(server.startCommand, "test-api-key") {
		t.Errorf("start command = %q, want the key only in the header", server.startCommand)
	}
	if want := "s 16k -a-general"; server.startCommand != want {
		t.Errorf("start command = %q, want %q", server.startCommand, want)
	}
	if want := append([]byte{'p'}, audio...); string(server.audio) != string(want) {
		t.Errorf("audio frame = %v, want %v", server.audio, want)
	}
	if !server.ended {
		t.Error("the server did not receive the end command")
	}

	wantKinds := []StreamEventKind{StreamSpeechStart, StreamRecognitionStart, StreamFinal, StreamSessionClosed}
	for i, want := range wantKinds {
		msg, err := session.Receive(context.Background())
		if err != nil {
			t.Fatalf("Receive %d: %v", i, err)
		}
		if msg.Kind != want {
			t.Fatalf("Receive %d kind = %v, want %v", i, msg.Kind, want)
		}
		if want == StreamSpeechStart && msg.At != 6200*time.Millisecond {
			t.Errorf("speech start = %v, want 6.2s", msg.At)
		}
	}
}

func TestDialStreamRejectedStart(t *testing.T) {
	t.Parallel()

	server := &streamServer{}
	ts := httptest.NewServer(server.handler(t, true))
	t.Cleanup(ts.Close)

	_, err := dialStream(context.Background(), wsURL(t, ts), StreamOptions{
		AudioFormat: "16k",
		Engine:      "-a-general",
		APIKey:      "test-api-key",
	})
	if err == nil {
		t.Fatal("dialStream succeeded, want the start rejection")
	}
	if !strings.Contains(err.Error(), "invalid authorization") {
		t.Errorf("error = %v, want the server message", err)
	}
	if strings.Contains(err.Error(), "test-api-key") {
		t.Errorf("error = %v, want no API key in it", err)
	}
}

func TestDialStreamRequiresAPIKey(t *testing.T) {
	t.Parallel()

	_, err := dialStream(context.Background(), "ws://127.0.0.1:1", StreamOptions{
		AudioFormat: "16k",
		Engine:      "-a-general",
	})
	if err == nil {
		t.Fatal("dialStream succeeded, want a validation error")
	}
}

func TestDialStreamRejectsAnEndpointThatWouldRetainAudio(t *testing.T) {
	t.Parallel()

	_, err := dialStream(context.Background(), "ws://127.0.0.1:1/v1/nolog", StreamOptions{
		AudioFormat: "16k",
		Engine:      "-a-general",
		APIKey:      "test-api-key",
	})
	if err == nil {
		t.Fatal("dialStream succeeded, want the endpoint guard to stop it")
	}
}
