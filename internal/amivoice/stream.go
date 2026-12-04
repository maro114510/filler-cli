package amivoice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The streaming interface keeps one WebSocket session open and returns
// recognition results as they are produced. It shares the API origin with the
// synchronous interface, and the path alone decides whether AmiVoice may keep
// the audio, so the endpoint is built here rather than passed in.
const (
	defaultStreamBaseURL  = "wss://acp-api.amivoice.com"
	streamPathLogOptOut   = "/v1/nolog/"
	streamPathLogRetained = "/v1/"
)

// StreamOptions controls one streaming session.
type StreamOptions struct {
	// AudioFormat is the format of the audio sent in this session, such as
	// "16k". It is required.
	AudioFormat string
	// Engine is the recognition engine, such as "-a-general". It is required.
	Engine string
	// APIKey authenticates the session. DialStream sends it in the opening
	// HTTP request header, so it never appears in the protocol text.
	APIKey string
	// Params are optional request parameters, sent in this order.
	Params []StreamParam
	// LogRetention selects the endpoint. The zero value opts out of logging.
	LogRetention LogRetention
}

// StreamParam is one request parameter of the start command.
type StreamParam struct {
	Key   string
	Value string
}

// StreamEventKind identifies one message the server sends.
type StreamEventKind int

const (
	// StreamAckStart is the answer to the start command.
	StreamAckStart StreamEventKind = iota
	// StreamAckAudio is the answer to an audio frame; the server only sends it
	// when the frame failed.
	StreamAckAudio
	// StreamSessionClosed ends the session, either after the end command or
	// because the server closed it.
	StreamSessionClosed
	// StreamSpeechStart reports that speech detection found a speech segment.
	StreamSpeechStart
	// StreamSpeechEnd reports the end of a speech segment.
	StreamSpeechEnd
	// StreamRecognitionStart reports that recognition of a segment began.
	StreamRecognitionStart
	// StreamInterim carries a recognition result that may still change.
	StreamInterim
	// StreamFinal carries the result of one finished speech segment.
	StreamFinal
	// StreamServerInfo carries information the server generates for optional
	// features; it is absent when none of them is in use.
	StreamServerInfo
)

// StreamMessage is one decoded message from the streaming server.
type StreamMessage struct {
	Kind StreamEventKind
	// Error reports that the server rejected the command or reported a
	// failure. Message then holds its reason.
	Error bool
	// Message is the server's reason for an error or for closing the session.
	Message string
	// At is the position in the audio for the speech events, and zero otherwise.
	At time.Duration
	// Result carries the recognition result of an interim or final event.
	Result *StreamResult
	// Raw holds the payload of a server information event.
	Raw string
}

// StreamResult is one recognition result from a streaming session.
type StreamResult struct {
	// UtteranceID identifies this result within the session.
	UtteranceID string
	// Text is every finished segment of the session joined together.
	Text string
	// Code is empty on success and holds the failure code otherwise.
	Code string
	// Message describes a failure.
	Message string
	// Utterances holds the finished speech segments of this result.
	Utterances []StreamUtterance
}

// StreamUtterance is one finished speech segment.
type StreamUtterance struct {
	// Start and End are positions in the audio sent in this session, which
	// restarts at zero when a new session opens.
	Start      time.Duration
	End        time.Duration
	Text       string
	Confidence float64
	Tokens     []StreamToken
}

// StreamToken is one morpheme of a finished speech segment.
type StreamToken struct {
	Written    string
	Spoken     string
	Confidence float64
	Start      time.Duration
	End        time.Duration
}

// StreamCommandError reports a command the server rejected, with the reason it
// returned. Command is "s", "p" or "e". The message never holds the API key.
type StreamCommandError struct {
	Command string
	Message string
}

func (e *StreamCommandError) Error() string {
	return fmt.Sprintf("amivoice: %s command rejected: %s", e.Command, e.Message)
}

// StreamTransport carries the protocol frames of one session. A text frame
// holds one command or event line and a binary frame holds one audio frame.
// DialStream supplies the WebSocket implementation.
type StreamTransport interface {
	WriteText(ctx context.Context, message string) error
	WriteBinary(ctx context.Context, data []byte) error
	ReadText(ctx context.Context) (string, error)
	Close() error
}

// StreamSession is one open streaming session. SendAudio and Receive may be
// called from different goroutines, because a transport carries each direction
// on its own.
type StreamSession struct {
	transport StreamTransport
}

// streamEndpoint returns the WebSocket endpoint for r. A base URL that carries
// a path is rejected, because the path is what selects log retention and a
// second one appended to it would silently send audio to the wrong endpoint.
func streamEndpoint(base string, r LogRetention) (string, error) {
	if base == "" {
		return "", errors.New("amivoice: the streaming base URL is empty")
	}

	parsed, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("amivoice: parsing the streaming base URL: %w", err)
	}
	if parsed.Scheme != "wss" && parsed.Scheme != "ws" {
		return "", fmt.Errorf("amivoice: the streaming base URL must use ws or wss, got %q", parsed.Scheme)
	}
	if parsed.Host == "" {
		return "", errors.New("amivoice: the streaming base URL has no host")
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return "", fmt.Errorf("amivoice: the streaming base URL must not carry a path, got %q", parsed.Path)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("amivoice: the streaming base URL must not carry a query or fragment")
	}

	path := streamPathLogRetained
	if r == LogRetentionNone {
		path = streamPathLogOptOut
	}
	return parsed.Scheme + "://" + parsed.Host + path, nil
}

// startCommand formats the line that opens a recognition request.
func (o StreamOptions) startCommand() (string, error) {
	format, err := streamToken(o.AudioFormat, "audio format")
	if err != nil {
		return "", err
	}
	engine, err := streamToken(o.Engine, "engine")
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.WriteString("s ")
	b.WriteString(format)
	b.WriteByte(' ')
	b.WriteString(engine)
	for _, param := range o.Params {
		if param.Key == "" {
			return "", errors.New("amivoice: a streaming parameter has no name")
		}
		if strings.ContainsAny(param.Key, " \t\r\n=\"") {
			return "", fmt.Errorf("amivoice: the streaming parameter name %q holds a separator", param.Key)
		}
		value, err := streamParamValue(param.Value)
		if err != nil {
			return "", fmt.Errorf("amivoice: parameter %q: %w", param.Key, err)
		}
		b.WriteByte(' ')
		b.WriteString(param.Key)
		b.WriteByte('=')
		b.WriteString(value)
	}
	return b.String(), nil
}

// streamToken rejects a value the protocol cannot carry as one bare word.
func streamToken(value, name string) (string, error) {
	if value == "" {
		return "", fmt.Errorf("amivoice: the streaming %s is empty", name)
	}
	if strings.ContainsAny(value, " \t\r\n") {
		return "", fmt.Errorf("amivoice: the streaming %s %q holds whitespace", name, value)
	}
	return value, nil
}

// streamParamValue quotes a value that holds a space, as the protocol requires,
// and rejects the characters that would break the line or the quoting.
func streamParamValue(value string) (string, error) {
	if strings.ContainsAny(value, "\"\r\n\t") {
		return "", errors.New("the value holds a quote or a control character")
	}
	if strings.ContainsRune(value, ' ') {
		return `"` + value + `"`, nil
	}
	return value, nil
}

// StartStream opens a session by sending the start command and waiting for its
// acknowledgement. The caller keeps the transport open for the session's life.
func StartStream(ctx context.Context, transport StreamTransport, opts StreamOptions) (*StreamSession, error) {
	command, err := opts.startCommand()
	if err != nil {
		return nil, err
	}
	if err := transport.WriteText(ctx, command); err != nil {
		return nil, fmt.Errorf("amivoice: sending the start command: %w", err)
	}

	message, err := readStreamMessage(ctx, transport)
	if err != nil {
		return nil, err
	}
	if message.Kind != StreamAckStart {
		return nil, fmt.Errorf("amivoice: expected the start acknowledgement, got event kind %d", message.Kind)
	}
	if message.Error {
		return nil, &StreamCommandError{Command: "s", Message: message.Message}
	}
	return &StreamSession{transport: transport}, nil
}

// SendAudio sends one audio frame. The frame is the audio itself prefixed with
// the protocol's frame type, so a chunk of any size the caller reads from the
// source may be passed as is.
func (s *StreamSession) SendAudio(ctx context.Context, audio []byte) error {
	if len(audio) == 0 {
		return errors.New("amivoice: the audio frame is empty")
	}

	frame := make([]byte, 0, len(audio)+1)
	frame = append(frame, 'p')
	frame = append(frame, audio...)
	if err := s.transport.WriteBinary(ctx, frame); err != nil {
		return fmt.Errorf("amivoice: sending an audio frame: %w", err)
	}
	return nil
}

// End tells the server that no more audio follows. Results already under way
// still arrive, until Receive returns StreamSessionClosed.
func (s *StreamSession) End(ctx context.Context) error {
	if err := s.transport.WriteText(ctx, "e"); err != nil {
		return fmt.Errorf("amivoice: sending the end command: %w", err)
	}
	return nil
}

// Receive returns the next message from the server. A closed session reports
// StreamSessionClosed, with Error set and Message holding the reason when the
// server closed it rather than the client.
func (s *StreamSession) Receive(ctx context.Context) (StreamMessage, error) {
	return readStreamMessage(ctx, s.transport)
}

// Close closes the transport.
func (s *StreamSession) Close() error {
	if err := s.transport.Close(); err != nil {
		return fmt.Errorf("amivoice: closing the streaming session: %w", err)
	}
	return nil
}

func readStreamMessage(ctx context.Context, transport StreamTransport) (StreamMessage, error) {
	line, err := transport.ReadText(ctx)
	if err != nil {
		return StreamMessage{}, fmt.Errorf("amivoice: reading a streaming message: %w", err)
	}
	message, err := parseStreamMessage(line)
	if err != nil {
		return StreamMessage{}, err
	}
	return message, nil
}

// parseStreamMessage decodes one protocol line. Lower-case s, p and e answer a
// command, and a message after them makes that answer a rejection; upper-case
// S, E, C, U, A and G report what the recognizer found.
func parseStreamMessage(line string) (StreamMessage, error) {
	kind, rest, _ := strings.Cut(line, " ")
	if kind == "" {
		return StreamMessage{}, errors.New("amivoice: the streaming message is empty")
	}

	switch kind {
	case "s":
		return commandAnswer(StreamAckStart, rest), nil
	case "p":
		return commandAnswer(StreamAckAudio, rest), nil
	case "e":
		return commandAnswer(StreamSessionClosed, rest), nil
	case "S", "E":
		at, err := parseStreamPosition(rest)
		if err != nil {
			return StreamMessage{}, err
		}
		event := StreamMessage{At: at}
		if kind == "S" {
			event.Kind = StreamSpeechStart
		} else {
			event.Kind = StreamSpeechEnd
		}
		return event, nil
	case "C":
		return StreamMessage{Kind: StreamRecognitionStart}, nil
	case "U", "A":
		result, err := decodeStreamResult(rest)
		if err != nil {
			return StreamMessage{}, err
		}
		event := StreamMessage{Result: result}
		if kind == "A" {
			event.Kind = StreamFinal
		} else {
			event.Kind = StreamInterim
		}
		if result.Code != "" {
			event.Error = true
			event.Message = result.Message
		}
		return event, nil
	case "G":
		return StreamMessage{Kind: StreamServerInfo, Raw: rest}, nil
	default:
		return StreamMessage{}, fmt.Errorf("amivoice: unknown streaming message type %q", kind)
	}
}

// commandAnswer reads a lower-case answer, which carries its rejection reason
// after the letter.
func commandAnswer(kind StreamEventKind, rest string) StreamMessage {
	message := StreamMessage{Kind: kind}
	if rest != "" {
		message.Error = true
		message.Message = rest
	}
	return message
}

// parseStreamPosition reads the millisecond position of a speech event.
func parseStreamPosition(rest string) (time.Duration, error) {
	if rest == "" {
		return 0, errors.New("amivoice: the speech event has no position")
	}
	ms, err := strconv.ParseInt(rest, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("amivoice: the speech event position %q is not a number", rest)
	}
	if ms < 0 {
		return 0, fmt.Errorf("amivoice: the speech event position %d is negative", ms)
	}
	return time.Duration(ms) * time.Millisecond, nil
}

// streamResultPacket mirrors the JSON of the interim and final events.
type streamResultPacket struct {
	Results []struct {
		Confidence float64 `json:"confidence"`
		StartTime  int64   `json:"starttime"`
		EndTime    int64   `json:"endtime"`
		Text       string  `json:"text"`
		Tokens     []struct {
			Written    string  `json:"written"`
			Spoken     string  `json:"spoken"`
			Confidence float64 `json:"confidence"`
			StartTime  int64   `json:"starttime"`
			EndTime    int64   `json:"endtime"`
		} `json:"tokens"`
	} `json:"results"`
	UtteranceID string `json:"utteranceid"`
	Text        string `json:"text"`
	Code        string `json:"code"`
	Message     string `json:"message"`
}

func decodeStreamResult(data string) (*StreamResult, error) {
	var packet streamResultPacket
	if err := json.Unmarshal([]byte(data), &packet); err != nil {
		return nil, fmt.Errorf("amivoice: decoding a streaming result: %w", err)
	}

	result := &StreamResult{
		UtteranceID: packet.UtteranceID,
		Text:        packet.Text,
		Code:        packet.Code,
		Message:     packet.Message,
		Utterances:  make([]StreamUtterance, 0, len(packet.Results)),
	}
	for _, segment := range packet.Results {
		utterance := StreamUtterance{
			Start:      time.Duration(segment.StartTime) * time.Millisecond,
			End:        time.Duration(segment.EndTime) * time.Millisecond,
			Text:       segment.Text,
			Confidence: segment.Confidence,
			Tokens:     make([]StreamToken, 0, len(segment.Tokens)),
		}
		for _, token := range segment.Tokens {
			utterance.Tokens = append(utterance.Tokens, StreamToken{
				Written:    token.Written,
				Spoken:     token.Spoken,
				Confidence: token.Confidence,
				Start:      time.Duration(token.StartTime) * time.Millisecond,
				End:        time.Duration(token.EndTime) * time.Millisecond,
			})
		}
		result.Utterances = append(result.Utterances, utterance)
	}
	return result, nil
}
