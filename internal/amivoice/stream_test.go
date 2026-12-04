package amivoice

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// scriptedTransport is a StreamTransport that answers from a fixed script, so
// the protocol tests never open a socket.
type scriptedTransport struct {
	writesText   []string
	writesBinary [][]byte
	lines        []string
	readErr      error
	closed       bool
}

func (s *scriptedTransport) WriteText(_ context.Context, msg string) error {
	s.writesText = append(s.writesText, msg)
	return nil
}

func (s *scriptedTransport) WriteBinary(_ context.Context, data []byte) error {
	s.writesBinary = append(s.writesBinary, append([]byte(nil), data...))
	return nil
}

func (s *scriptedTransport) ReadText(_ context.Context) (string, error) {
	if len(s.lines) == 0 {
		if s.readErr != nil {
			return "", s.readErr
		}
		return "", errors.New("script exhausted")
	}
	line := s.lines[0]
	s.lines = s.lines[1:]
	return line, nil
}

func (s *scriptedTransport) Close() error {
	s.closed = true
	return nil
}

const streamFinalJSON = `{"results":[{"confidence":0.984,"starttime":6200,"endtime":7432,"tags":[],"rulename":"","text":"おはようございます。","tokens":[{"written":"おはようございます","confidence":0.98,"starttime":6504,"endtime":7224,"spoken":"おはようございます"}]}],"utteranceid":"u-1","text":"おはようございます。","code":"","message":""}`

func TestStreamEndpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		base      string
		retention LogRetention
		want      string
		wantErr   bool
	}{
		{
			name:      "log-opt-out keeps the trailing slash",
			base:      defaultStreamBaseURL,
			retention: LogRetentionNone,
			want:      "wss://acp-api.amivoice.com/v1/nolog/",
		},
		{
			name:      "log-retained endpoint",
			base:      defaultStreamBaseURL,
			retention: LogRetentionKeep,
			want:      "wss://acp-api.amivoice.com/v1/",
		},
		{
			name:      "trailing slash on the base is tolerated",
			base:      "wss://acp-api.amivoice.com/",
			retention: LogRetentionNone,
			want:      "wss://acp-api.amivoice.com/v1/nolog/",
		},
		{
			name:      "a base that already carries a path is rejected",
			base:      "wss://acp-api.amivoice.com/v1/nolog",
			retention: LogRetentionNone,
			wantErr:   true,
		},
		{
			name:      "a non-WebSocket scheme is rejected",
			base:      "https://acp-api.amivoice.com",
			retention: LogRetentionNone,
			wantErr:   true,
		},
		{
			name:      "an empty base is rejected",
			base:      "",
			retention: LogRetentionNone,
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := streamEndpoint(tt.base, tt.retention)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("streamEndpoint(%q) = %q, want an error", tt.base, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("streamEndpoint(%q): %v", tt.base, err)
			}
			if got != tt.want {
				t.Errorf("streamEndpoint(%q) = %q, want %q", tt.base, got, tt.want)
			}
		})
	}
}

func TestStreamOptionsStartCommand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		opts    StreamOptions
		want    string
		wantErr bool
	}{
		{
			name: "audio format and engine only",
			opts: StreamOptions{AudioFormat: "16k", Engine: "-a-general"},
			want: "s 16k -a-general",
		},
		{
			name: "parameters keep their order",
			opts: StreamOptions{
				AudioFormat: "16k",
				Engine:      "-a-general",
				Params: []StreamParam{
					{Key: "keepFillerToken", Value: "1"},
					{Key: "resultUpdatedInterval", Value: "1000"},
				},
			},
			want: "s 16k -a-general keepFillerToken=1 resultUpdatedInterval=1000",
		},
		{
			name: "a value with a space is quoted",
			opts: StreamOptions{
				AudioFormat: "MSB16K",
				Engine:      "-a-general",
				Params:      []StreamParam{{Key: "profileWords", Value: "AMI あみ|AmiVoice あみぼいす"}},
			},
			want: `s MSB16K -a-general profileWords="AMI あみ|AmiVoice あみぼいす"`,
		},
		{
			name:    "a missing audio format is rejected",
			opts:    StreamOptions{Engine: "-a-general"},
			wantErr: true,
		},
		{
			name:    "a missing engine is rejected",
			opts:    StreamOptions{AudioFormat: "16k"},
			wantErr: true,
		},
		{
			name: "a parameter key with a space is rejected",
			opts: StreamOptions{
				AudioFormat: "16k",
				Engine:      "-a-general",
				Params:      []StreamParam{{Key: "two words", Value: "1"}},
			},
			wantErr: true,
		},
		{
			name: "a parameter value with a line break is rejected",
			opts: StreamOptions{
				AudioFormat: "16k",
				Engine:      "-a-general",
				Params:      []StreamParam{{Key: "profileWords", Value: "a\nb"}},
			},
			wantErr: true,
		},
		{
			name: "a parameter value with a double quote is rejected",
			opts: StreamOptions{
				AudioFormat: "16k",
				Engine:      "-a-general",
				Params:      []StreamParam{{Key: "profileWords", Value: `say "hi"`}},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := tt.opts.startCommand()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("startCommand() = %q, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("startCommand(): %v", err)
			}
			if got != tt.want {
				t.Errorf("startCommand() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseStreamMessage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		line     string
		wantKind StreamEventKind
		wantErr  bool
		wantAt   time.Duration
		wantText string
		wantMsg  string
		wantFail bool
	}{
		{name: "start accepted", line: "s", wantKind: StreamAckStart},
		{name: "start rejected", line: "s invalid authorization", wantKind: StreamAckStart, wantMsg: "invalid authorization", wantFail: true},
		{name: "audio accepted", line: "p", wantKind: StreamAckAudio},
		{name: "audio rejected", line: "p can't feed audio data to recognizer server", wantKind: StreamAckAudio, wantMsg: "can't feed audio data to recognizer server", wantFail: true},
		{name: "session closed", line: "e", wantKind: StreamSessionClosed},
		{name: "session closed by timeout", line: "e timeout occurred", wantKind: StreamSessionClosed, wantMsg: "timeout occurred", wantFail: true},
		{name: "speech start", line: "S 6200", wantKind: StreamSpeechStart, wantAt: 6200 * time.Millisecond},
		{name: "speech end", line: "E 7450", wantKind: StreamSpeechEnd, wantAt: 7450 * time.Millisecond},
		{name: "recognition start", line: "C", wantKind: StreamRecognitionStart},
		{name: "interim result", line: `U {"results":[],"text":"おは","code":"","message":""}`, wantKind: StreamInterim, wantText: "おは"},
		{name: "final result", line: "A " + streamFinalJSON, wantKind: StreamFinal, wantText: "おはようございます。"},
		{name: "server info", line: `G {"type":"keepalive"}`, wantKind: StreamServerInfo, wantText: `{"type":"keepalive"}`},
		{name: "empty line", line: "", wantErr: true},
		{name: "unknown type", line: "X 1", wantErr: true},
		{name: "speech start without a position", line: "S", wantErr: true},
		{name: "speech start with a non-number", line: "S abc", wantErr: true},
		{name: "final result with broken JSON", line: "A {", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseStreamMessage(tt.line)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseStreamMessage(%q) = %+v, want an error", tt.line, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseStreamMessage(%q): %v", tt.line, err)
			}
			if got.Kind != tt.wantKind {
				t.Errorf("Kind = %v, want %v", got.Kind, tt.wantKind)
			}
			if got.At != tt.wantAt {
				t.Errorf("At = %v, want %v", got.At, tt.wantAt)
			}
			if got.Message != tt.wantMsg {
				t.Errorf("Message = %q, want %q", got.Message, tt.wantMsg)
			}
			if got.Error != tt.wantFail {
				t.Errorf("Error = %v, want %v", got.Error, tt.wantFail)
			}
			switch {
			case tt.wantKind == StreamServerInfo:
				if got.Raw != tt.wantText {
					t.Errorf("Raw = %q, want %q", got.Raw, tt.wantText)
				}
			case tt.wantText != "":
				if got.Result == nil || got.Result.Text != tt.wantText {
					t.Errorf("Result = %+v, want text %q", got.Result, tt.wantText)
				}
			}
		})
	}
}

func TestParseStreamFinalResultFields(t *testing.T) {
	t.Parallel()

	msg, err := parseStreamMessage("A " + streamFinalJSON)
	if err != nil {
		t.Fatalf("parseStreamMessage: %v", err)
	}
	if msg.Result == nil {
		t.Fatal("Result is nil")
	}
	if msg.Result.UtteranceID != "u-1" {
		t.Errorf("UtteranceID = %q, want u-1", msg.Result.UtteranceID)
	}
	if len(msg.Result.Utterances) != 1 {
		t.Fatalf("len(Utterances) = %d, want 1", len(msg.Result.Utterances))
	}
	utterance := msg.Result.Utterances[0]
	if utterance.Start != 6200*time.Millisecond || utterance.End != 7432*time.Millisecond {
		t.Errorf("utterance span = %v..%v, want 6.2s..7.432s", utterance.Start, utterance.End)
	}
	if utterance.Confidence != 0.984 {
		t.Errorf("Confidence = %v, want 0.984", utterance.Confidence)
	}
	if len(utterance.Tokens) != 1 {
		t.Fatalf("len(Tokens) = %d, want 1", len(utterance.Tokens))
	}
	token := utterance.Tokens[0]
	if token.Written != "おはようございます" || token.Spoken != "おはようございます" {
		t.Errorf("token = %+v, want the written and spoken forms", token)
	}
	if token.Start != 6504*time.Millisecond || token.End != 7224*time.Millisecond {
		t.Errorf("token span = %v..%v, want 6.504s..7.224s", token.Start, token.End)
	}
}

func TestStartStream(t *testing.T) {
	t.Parallel()

	t.Run("sends the start command and waits for its acknowledgement", func(t *testing.T) {
		t.Parallel()

		transport := &scriptedTransport{lines: []string{"s"}}
		session, err := StartStream(context.Background(), transport, StreamOptions{
			AudioFormat: "16k",
			Engine:      "-a-general",
			Params:      []StreamParam{{Key: "keepFillerToken", Value: "1"}},
		})
		if err != nil {
			t.Fatalf("StartStream: %v", err)
		}
		if session == nil {
			t.Fatal("session is nil")
		}
		if want := "s 16k -a-general keepFillerToken=1"; len(transport.writesText) != 1 || transport.writesText[0] != want {
			t.Fatalf("writesText = %q, want [%q]", transport.writesText, want)
		}
	})

	t.Run("reports a rejected start command without echoing the key", func(t *testing.T) {
		t.Parallel()

		transport := &scriptedTransport{lines: []string{"s invalid authorization"}}
		_, err := StartStream(context.Background(), transport, StreamOptions{AudioFormat: "16k", Engine: "-a-general"})
		if err == nil {
			t.Fatal("StartStream succeeded, want an error")
		}
		var commandErr *StreamCommandError
		if !errors.As(err, &commandErr) {
			t.Fatalf("error type = %T, want *StreamCommandError", err)
		}
		if commandErr.Command != "s" || commandErr.Message != "invalid authorization" {
			t.Errorf("error = %+v, want the command and its message", commandErr)
		}
	})

	t.Run("an unexpected first message is an error", func(t *testing.T) {
		t.Parallel()

		transport := &scriptedTransport{lines: []string{"S 100"}}
		if _, err := StartStream(context.Background(), transport, StreamOptions{AudioFormat: "16k", Engine: "-a-general"}); err == nil {
			t.Fatal("StartStream succeeded, want an error")
		}
	})
}

func TestStreamSessionSendsAudioAndEnd(t *testing.T) {
	t.Parallel()

	transport := &scriptedTransport{lines: []string{"s"}}
	session, err := StartStream(context.Background(), transport, StreamOptions{AudioFormat: "16k", Engine: "-a-general"})
	if err != nil {
		t.Fatalf("StartStream: %v", err)
	}

	audio := []byte{0x01, 0x02, 0x03}
	if err := session.SendAudio(context.Background(), audio); err != nil {
		t.Fatalf("SendAudio: %v", err)
	}
	if len(transport.writesBinary) != 1 {
		t.Fatalf("writesBinary = %d, want 1", len(transport.writesBinary))
	}
	want := append([]byte{'p'}, audio...)
	if string(transport.writesBinary[0]) != string(want) {
		t.Errorf("binary frame = %v, want %v", transport.writesBinary[0], want)
	}

	if err := session.SendAudio(context.Background(), nil); err == nil {
		t.Error("SendAudio(nil) succeeded, want an error")
	}

	if err := session.End(context.Background()); err != nil {
		t.Fatalf("End: %v", err)
	}
	if len(transport.writesText) != 2 || transport.writesText[1] != "e" {
		t.Errorf("writesText = %q, want the start command then \"e\"", transport.writesText)
	}
}

func TestStreamSessionReceive(t *testing.T) {
	t.Parallel()

	transport := &scriptedTransport{lines: []string{"s", "S 6200", "A " + streamFinalJSON, "e"}}
	session, err := StartStream(context.Background(), transport, StreamOptions{AudioFormat: "16k", Engine: "-a-general"})
	if err != nil {
		t.Fatalf("StartStream: %v", err)
	}

	wantKinds := []StreamEventKind{StreamSpeechStart, StreamFinal, StreamSessionClosed}
	for i, want := range wantKinds {
		msg, err := session.Receive(context.Background())
		if err != nil {
			t.Fatalf("Receive %d: %v", i, err)
		}
		if msg.Kind != want {
			t.Fatalf("Receive %d kind = %v, want %v", i, msg.Kind, want)
		}
	}
}

func TestStreamSessionReceiveWrapsReadErrors(t *testing.T) {
	t.Parallel()

	transport := &scriptedTransport{lines: []string{"s"}}
	session, err := StartStream(context.Background(), transport, StreamOptions{AudioFormat: "16k", Engine: "-a-general"})
	if err != nil {
		t.Fatalf("StartStream: %v", err)
	}

	transport.readErr = errors.New("connection reset")
	_, err = session.Receive(context.Background())
	if err == nil {
		t.Fatal("Receive succeeded, want an error")
	}
	if !strings.Contains(err.Error(), "connection reset") {
		t.Errorf("error = %v, want it to carry the read failure", err)
	}
}
