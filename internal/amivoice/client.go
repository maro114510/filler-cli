package amivoice

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// defaultBaseURL is the AmiVoice API origin. The path is chosen per request so
// that log retention is decided by the caller's Options, not by a constant.
const defaultBaseURL = "https://acp-api.amivoice.com"

const (
	syncPathLogOptOut   = "/v1/nolog/recognize"
	syncPathLogRetained = "/v1/recognize"
)

// maxSyncAudioBytes is the audio size AmiVoice accepts in one synchronous
// request. Longer audio must go through the asynchronous interface.
const maxSyncAudioBytes int64 = 16_777_215

const defaultTimeout = 60 * time.Second

var supportedExtensions = map[string]bool{
	".wav": true,
	".mp3": true,
}

// LogRetention declares whether AmiVoice may keep the submitted audio.
// The zero value sends nothing that may be retained.
type LogRetention int

const (
	// LogRetentionNone sends the audio to the log-opt-out endpoint.
	LogRetentionNone LogRetention = iota
	// LogRetentionKeep sends the audio to the endpoint that retains it.
	LogRetentionKeep
)

// ErrNoSpeech reports that AmiVoice accepted the audio but detected no speech.
var ErrNoSpeech = errors.New("amivoice: no speech detected")

// APIError reports an application-level failure code returned by AmiVoice
// with an HTTP 200 response.
type APIError struct {
	Code    string
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("amivoice: %s: %s", e.Code, e.Message)
}

// Options controls the recognition parameters sent to the AmiVoice API.
type Options struct {
	// GrammarFileNames specifies the engine name (e.g. "-a-general").
	// End-to-End engines suppress filler tokens and must not be used.
	GrammarFileNames string
	// KeepFillerToken enables filler token output when set to 1.
	KeepFillerToken int // 0 or 1
	// LogRetention selects the endpoint; LogRetentionNone is the default.
	LogRetention LogRetention
}

// Token represents a single morpheme returned by the AmiVoice API.
// StartTime and EndTime are in seconds relative to the start of the audio.
type Token struct {
	Written    string
	Spoken     string
	Confidence float64
	StartTime  float64
	EndTime    float64
}

// Result holds the recognition output for one utterance segment.
type Result struct {
	Text   string
	Tokens []Token
}

// Response is the top-level recognition result returned by Send.
type Response struct {
	// Text is the concatenation of all Result.Text values.
	Text    string
	Results []Result
	// Code is AmiVoice's result code: empty on success, "o" when no speech was found.
	Code string
	// Message is the statement that accompanies Code.
	Message string
}

// Client sends audio to the AmiVoice synchronous HTTP API.
type Client struct {
	apiKey     string
	endpoint   string
	httpClient *http.Client
}

func maskKey(key string) string {
	if len(key) <= 4 {
		return "****"
	}
	return key[:4] + "****"
}

func New(apiKey string) *Client {
	return &Client{
		apiKey:   apiKey,
		endpoint: defaultBaseURL,
		httpClient: &http.Client{
			Timeout: defaultTimeout,
		},
	}
}

// syncPath returns the synchronous endpoint path for the requested retention.
func syncPath(retention LogRetention) (string, error) {
	switch retention {
	case LogRetentionNone:
		return syncPathLogOptOut, nil
	case LogRetentionKeep:
		return syncPathLogRetained, nil
	default:
		return "", fmt.Errorf("amivoice: unknown log retention %d", retention)
	}
}

// encodeParamValue percent-encodes one value of the d parameter. url.QueryEscape
// writes a space as "+", which the API does not read as a space, so it becomes
// %20; a literal "+" is already %2B and stays unambiguous.
func encodeParamValue(value string) string {
	return strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
}

func (c *Client) Send(audioPath string, opts Options) (*Response, error) {
	ext := strings.ToLower(filepath.Ext(audioPath))
	if !supportedExtensions[ext] {
		return nil, fmt.Errorf("amivoice: unsupported audio format %q", ext)
	}

	path, err := syncPath(opts.LogRetention)
	if err != nil {
		return nil, err
	}

	f, err := os.Open(audioPath)
	if err != nil {
		return nil, fmt.Errorf("amivoice: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("amivoice: stat audio: %w", err)
	}
	if info.Size() > maxSyncAudioBytes {
		return nil, fmt.Errorf(
			"amivoice: audio is %d bytes, over the synchronous limit of %d bytes; use the asynchronous interface",
			info.Size(), maxSyncAudioBytes)
	}

	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)

	if err := w.WriteField("u", c.apiKey); err != nil {
		return nil, fmt.Errorf("amivoice: write field u: %w", err)
	}

	d := fmt.Sprintf("grammarFileNames=%s keepFillerToken=%d",
		encodeParamValue(opts.GrammarFileNames), opts.KeepFillerToken)
	if err := w.WriteField("d", d); err != nil {
		return nil, fmt.Errorf("amivoice: write field d: %w", err)
	}

	// 'a' must be the last multipart part per AmiVoice spec.
	part, err := w.CreateFormFile("a", filepath.Base(audioPath))
	if err != nil {
		return nil, fmt.Errorf("amivoice: create form file: %w", err)
	}
	if _, err := io.Copy(part, f); err != nil {
		return nil, fmt.Errorf("amivoice: copy audio: %w", err)
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("amivoice: close writer: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, c.endpoint+path, &buf)
	if err != nil {
		return nil, fmt.Errorf("amivoice: new request: %w", err)
	}
	req.Header.Set("Content-Type", w.FormDataContentType())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("amivoice: do request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("amivoice: read response body: %w", err)
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("amivoice: %s: %s", resp.Status, body)
	}

	return parseResponse(body)
}

// internal JSON types matching AmiVoice's snake_case field names.
type apiToken struct {
	Written    string  `json:"written"`
	Spoken     string  `json:"spoken"`
	Confidence float64 `json:"confidence"`
	StartTime  float64 `json:"starttime"`
	EndTime    float64 `json:"endtime"`
}

type apiResult struct {
	Text   string     `json:"text"`
	Tokens []apiToken `json:"tokens"`
}

type apiResponse struct {
	Results []apiResult `json:"results"`
	Text    string      `json:"text"`
	Code    string      `json:"code"`
	Message string      `json:"message"`
}

func parseResponse(body []byte) (*Response, error) {
	var raw apiResponse
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("amivoice: parse response: %w", err)
	}

	// AmiVoice reports application-level outcomes in code even on HTTP 200.
	// "o" means the audio had no speech, which is a result the caller must see
	// apart from a failed request; every other code is a failure.
	switch raw.Code {
	case "":
	case "o":
		return nil, fmt.Errorf("%w: %s", ErrNoSpeech, raw.Message)
	default:
		return nil, &APIError{Code: raw.Code, Message: raw.Message}
	}

	out := &Response{
		Text:    raw.Text,
		Results: make([]Result, len(raw.Results)),
		Code:    raw.Code,
		Message: raw.Message,
	}
	for i, r := range raw.Results {
		tokens := make([]Token, len(r.Tokens))
		for j, t := range r.Tokens {
			tokens[j] = Token{
				Written:    t.Written,
				Spoken:     t.Spoken,
				Confidence: t.Confidence,
				StartTime:  t.StartTime / 1000.0, // AmiVoice returns ms → convert to s
				EndTime:    t.EndTime / 1000.0,
			}
		}
		out.Results[i] = Result{Text: r.Text, Tokens: tokens}
	}
	return out, nil
}
