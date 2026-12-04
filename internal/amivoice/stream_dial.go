package amivoice

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/coder/websocket"
)

// DialStream opens a streaming session against the AmiVoice WebSocket
// interface and waits for the start command to be accepted.
//
// The API key travels in the opening HTTP request header instead of the start
// command, so it cannot end up in a captured command line or a server log of
// the protocol text.
func DialStream(ctx context.Context, opts StreamOptions) (*StreamSession, error) {
	return dialStream(ctx, defaultStreamBaseURL, opts)
}

// dialStream takes the base URL so a test can point it at a local server.
func dialStream(ctx context.Context, base string, opts StreamOptions) (*StreamSession, error) {
	endpoint, err := streamEndpoint(base, opts.LogRetention)
	if err != nil {
		return nil, err
	}
	if opts.APIKey == "" {
		return nil, errors.New("amivoice: the streaming interface needs an API key")
	}

	header := http.Header{}
	header.Set("Authorization", "Bearer "+opts.APIKey)
	conn, resp, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		if resp != nil {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("amivoice: connecting to the streaming interface: %w (HTTP %d)", err, resp.StatusCode)
		}
		return nil, fmt.Errorf("amivoice: connecting to the streaming interface: %w", err)
	}

	transport := &webSocketTransport{conn: conn}
	session, err := StartStream(ctx, transport, opts)
	if err != nil {
		_ = conn.Close(websocket.StatusNormalClosure, "")
		return nil, err
	}
	return session, nil
}

// webSocketTransport adapts a WebSocket connection to StreamTransport.
type webSocketTransport struct {
	conn *websocket.Conn
}

func (t *webSocketTransport) WriteText(ctx context.Context, message string) error {
	if err := t.conn.Write(ctx, websocket.MessageText, []byte(message)); err != nil {
		return fmt.Errorf("amivoice: writing a text frame: %w", err)
	}
	return nil
}

func (t *webSocketTransport) WriteBinary(ctx context.Context, data []byte) error {
	if err := t.conn.Write(ctx, websocket.MessageBinary, data); err != nil {
		return fmt.Errorf("amivoice: writing a binary frame: %w", err)
	}
	return nil
}

func (t *webSocketTransport) ReadText(ctx context.Context) (string, error) {
	kind, data, err := t.conn.Read(ctx)
	if err != nil {
		return "", fmt.Errorf("amivoice: reading a frame: %w", err)
	}
	if kind != websocket.MessageText {
		return "", fmt.Errorf("amivoice: expected a text frame, got message type %d", kind)
	}
	return string(data), nil
}

func (t *webSocketTransport) Close() error {
	if err := t.conn.Close(websocket.StatusNormalClosure, ""); err != nil {
		return fmt.Errorf("amivoice: closing the connection: %w", err)
	}
	return nil
}
