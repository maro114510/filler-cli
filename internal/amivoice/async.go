package amivoice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// The asynchronous interface lives on its own origin and takes recordings far
// larger than the synchronous one, so it gets its own client rather than a
// mode on Client.
const defaultAsyncBaseURL = "https://acp-api-async.amivoice.com"

const asyncPathRecognitions = "/v2/recognitions"

// maxAsyncAudioBytes is the largest audio AmiVoice accepts in one asynchronous
// request.
const maxAsyncAudioBytes int64 = 2_147_483_647

// AsyncStatus is the state AmiVoice reports for an asynchronous job.
type AsyncStatus string

const (
	// StatusQueued means the job is waiting for a worker.
	StatusQueued AsyncStatus = "queued"
	// StatusStarted means a worker has taken the job but not begun recognising.
	StatusStarted AsyncStatus = "started"
	// StatusProcessing means recognition is running.
	StatusProcessing AsyncStatus = "processing"
	// StatusCompleted means the result is ready.
	StatusCompleted AsyncStatus = "completed"
	// StatusError means the job failed; the reason is in the error message.
	StatusError AsyncStatus = "error"
)

var (
	// ErrResultNotFound reports that AmiVoice no longer holds the result, which
	// it deletes some days after completion. Polling again will not recover it.
	ErrResultNotFound = errors.New("amivoice: asynchronous result not found")
	// ErrAsyncTimeout reports that the job did not reach a final state in time.
	ErrAsyncTimeout = errors.New("amivoice: asynchronous job did not finish in time")
)

// AsyncState is one snapshot of a job.
type AsyncState struct {
	Status       AsyncStatus
	AudioSize    int64
	AudioMD5     string
	ErrorMessage string
	// Response holds the recognition when Status is StatusCompleted.
	Response *Response
}

// StateStep records when a job first reported a status, so a caller can show
// or measure how long each phase took.
type StateStep struct {
	Status  AsyncStatus
	Elapsed time.Duration
}

// AsyncClient submits audio to the AmiVoice asynchronous HTTP interface (v2).
type AsyncClient struct {
	apiKey   string
	endpoint string
	// statusTimeout bounds one status read. It is short because a poll that
	// hangs is retried, and a separate budget keeps a large upload alive.
	statusTimeout time.Duration
	// uploadTimeout bounds one submission, which may carry up to 2 GiB.
	uploadTimeout time.Duration
	httpClient    *http.Client
}

const (
	defaultAsyncStatusTimeout = 60 * time.Second
	defaultAsyncUploadTimeout = 30 * time.Minute
)

// NewAsync returns a client for the asynchronous interface.
func NewAsync(apiKey string) *AsyncClient {
	return &AsyncClient{
		apiKey:        apiKey,
		endpoint:      defaultAsyncBaseURL,
		statusTimeout: defaultAsyncStatusTimeout,
		uploadTimeout: defaultAsyncUploadTimeout,
		// No whole-request timeout: it would also cap the upload, and the
		// per-phase budgets above are what each phase actually needs.
		httpClient: &http.Client{},
	}
}

// asyncParams builds the d parameter. Unlike the synchronous interface, log
// retention here is a request parameter, and the API keeps the audio unless
// loggingOptOut=True says otherwise.
func asyncParams(opts Options) (string, error) {
	d := fmt.Sprintf("grammarFileNames=%s keepFillerToken=%d",
		encodeParamValue(opts.GrammarFileNames), opts.KeepFillerToken)

	switch opts.LogRetention {
	case LogRetentionNone:
		d += " loggingOptOut=True"
	case LogRetentionKeep:
	default:
		return "", fmt.Errorf("amivoice: unknown log retention %d", opts.LogRetention)
	}
	return d, nil
}

// Submit uploads audio, starts a job, and returns the session ID that Status
// and Wait take.
func (c *AsyncClient) Submit(audioPath string, opts Options) (string, error) {
	ext := strings.ToLower(filepath.Ext(audioPath))
	if !supportedExtensions[ext] {
		return "", fmt.Errorf("amivoice: unsupported audio format %q", ext)
	}

	d, err := asyncParams(opts)
	if err != nil {
		return "", err
	}

	f, err := os.Open(audioPath)
	if err != nil {
		return "", fmt.Errorf("amivoice: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("amivoice: stat audio: %w", err)
	}
	if info.Size() > maxAsyncAudioBytes {
		return "", fmt.Errorf(
			"amivoice: audio is %d bytes, over the asynchronous limit of %d bytes",
			info.Size(), maxAsyncAudioBytes)
	}

	// Stream the body instead of buffering it: the interface accepts up to
	// 2 GiB, which does not fit comfortably in memory.
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		err := writeAsyncParts(mw, f, filepath.Base(audioPath), c.apiKey, d)
		if cerr := mw.Close(); err == nil {
			err = cerr
		}
		pw.CloseWithError(err)
	}()

	req, err := http.NewRequest(http.MethodPost, c.endpoint+asyncPathRecognitions, pr)
	if err != nil {
		return "", fmt.Errorf("amivoice: new request: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())

	ctx, cancel := context.WithTimeout(context.Background(), c.uploadTimeout)
	defer cancel()

	body, err := c.do(ctx, req)
	if err != nil {
		return "", err
	}

	var raw asyncSubmitJSON
	if err := json.Unmarshal(body, &raw); err != nil {
		return "", fmt.Errorf("amivoice: parse submit response: %w", err)
	}
	if raw.SessionID == "" {
		if raw.Code == "" && raw.Message == "" {
			return "", fmt.Errorf("amivoice: submit response carried no sessionid: %s", body)
		}
		return "", &APIError{Code: raw.Code, Message: raw.Message}
	}
	return raw.SessionID, nil
}

func writeAsyncParts(mw *multipart.Writer, audio io.Reader, audioName, apiKey, d string) error {
	if err := mw.WriteField("u", apiKey); err != nil {
		return fmt.Errorf("amivoice: write field u: %w", err)
	}
	if err := mw.WriteField("d", d); err != nil {
		return fmt.Errorf("amivoice: write field d: %w", err)
	}
	// 'a' must be the last multipart part per AmiVoice spec.
	part, err := mw.CreateFormFile("a", audioName)
	if err != nil {
		return fmt.Errorf("amivoice: create form file: %w", err)
	}
	if _, err := io.Copy(part, audio); err != nil {
		return fmt.Errorf("amivoice: copy audio: %w", err)
	}
	return nil
}

// Status fetches one snapshot of the job. It returns a Response only once the
// job completes, and an error once it has failed.
func (c *AsyncClient) Status(sessionID string) (*AsyncState, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.statusTimeout)
	defer cancel()
	return c.status(ctx, sessionID)
}

// status is Status under a caller-supplied deadline, so Wait can bound a poll
// by the time it has left rather than by the status budget alone.
func (c *AsyncClient) status(ctx context.Context, sessionID string) (*AsyncState, error) {
	if !validSessionID(sessionID) {
		return nil, fmt.Errorf("amivoice: invalid session id %q", sessionID)
	}

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		c.endpoint+asyncPathRecognitions+"/"+url.PathEscape(sessionID),
		nil)
	if err != nil {
		return nil, fmt.Errorf("amivoice: new request: %w", err)
	}
	// The asynchronous interface takes the key in this header; the query
	// string is not an option, so the key never lands in a server log.
	req.Header.Set("Authorization", "Bearer "+c.apiKey)

	body, err := c.do(ctx, req)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrResultNotFound, body)
		}
		return nil, err
	}

	var raw asyncStatusJSON
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("amivoice: parse status response: %w", err)
	}

	state := &AsyncState{
		Status:       raw.Status,
		AudioSize:    raw.AudioSize,
		AudioMD5:     raw.AudioMD5,
		ErrorMessage: raw.ErrorMessage,
	}

	switch raw.Status {
	case StatusQueued, StatusStarted, StatusProcessing:
		return state, nil
	case StatusCompleted:
		resp, err := parseAsyncResult(raw)
		if err != nil {
			return nil, err
		}
		state.Response = resp
		return state, nil
	case StatusError:
		return nil, asyncJobError(raw.ErrorMessage)
	default:
		return nil, fmt.Errorf("amivoice: unknown job status %q", raw.Status)
	}
}

// Wait polls until the job completes, fails, or the timeout passes, and returns
// the recognition plus the statuses it saw with their elapsed times.
func (c *AsyncClient) Wait(sessionID string, pollInterval, timeout time.Duration) (*Response, []StateStep, error) {
	if pollInterval <= 0 {
		return nil, nil, errors.New("amivoice: poll interval must be positive")
	}

	start := time.Now()
	var (
		steps []StateStep
		last  AsyncStatus
	)
	for {
		remaining := timeout - time.Since(start)
		if remaining <= 0 {
			return nil, steps, timeoutError(last, start)
		}

		// Bound this poll by the time left, so a slow status read cannot push
		// the whole wait past the caller's deadline.
		budget := min(remaining, c.statusTimeout)
		boundedByWait := remaining <= c.statusTimeout
		pollCtx, cancel := context.WithTimeout(context.Background(), budget)
		state, err := c.status(pollCtx, sessionID)
		timedOut := boundedByWait && errors.Is(pollCtx.Err(), context.DeadlineExceeded)
		cancel()
		if err != nil {
			if timedOut {
				return nil, steps, fmt.Errorf("%w: %v", ErrAsyncTimeout, err)
			}
			return nil, steps, err
		}

		if state.Status != last {
			steps = append(steps, StateStep{Status: state.Status, Elapsed: time.Since(start)})
			last = state.Status
		}
		if state.Status == StatusCompleted {
			return state.Response, steps, nil
		}

		// Sleep only what is left, so a poll interval longer than the timeout
		// still uses the whole window before giving up.
		if remaining = timeout - time.Since(start); remaining <= 0 {
			return nil, steps, timeoutError(last, start)
		}
		time.Sleep(min(pollInterval, remaining))
	}
}

func timeoutError(last AsyncStatus, start time.Time) error {
	return fmt.Errorf("%w: still %s after %s",
		ErrAsyncTimeout, last, time.Since(start).Round(time.Millisecond))
}

// do sends the request under ctx and returns the body, turning a transport
// failure, a non-2xx status, or an unreadable body into an error.
func (c *AsyncClient) do(ctx context.Context, req *http.Request) ([]byte, error) {
	req = req.WithContext(ctx)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("amivoice: do request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("amivoice: read response body: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, errNotFound
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return body, fmt.Errorf("amivoice: %s: %s", resp.Status, body)
	}
	return body, nil
}

// errNotFound marks a 404 so Status can tell an expired result from a failure.
var errNotFound = errors.New("amivoice: not found")

var aminethCodeRe = regexp.MustCompile(`amineth_code='([^']*)'`)

// sessionIDRe bounds the session id to the characters AmiVoice issues. The id
// becomes part of the request path, so anything else is refused before a
// request is built rather than escaped and hoped for.
var sessionIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func validSessionID(sessionID string) bool {
	return sessionIDRe.MatchString(sessionID)
}

// asyncJobError turns the job's error message into the same classification the
// synchronous path uses: code 'o' is a rejection the caller must not retry,
// while any other failure is reported as an API error.
func asyncJobError(message string) error {
	if strings.TrimSpace(message) == "" {
		return &APIError{Code: "error", Message: "job failed without a message"}
	}
	m := aminethCodeRe.FindStringSubmatch(message)
	if len(m) == 2 {
		code := m[1]
		if code == "o" {
			return fmt.Errorf("%w: %s", ErrNoSpeech, message)
		}
		return &APIError{Code: code, Message: message}
	}
	return &APIError{Code: "error", Message: message}
}

// parseAsyncResult flattens the v2 result, which nests utterances inside
// segments, into the same Response the synchronous path returns.
func parseAsyncResult(raw asyncStatusJSON) (*Response, error) {
	if raw.Results == nil {
		return nil, errors.New("amivoice: completed job carried no results")
	}

	switch raw.Results.Code {
	case "":
	case "o":
		return nil, fmt.Errorf("%w: %s", ErrNoSpeech, raw.Results.Message)
	default:
		return nil, &APIError{Code: raw.Results.Code, Message: raw.Results.Message}
	}

	out := &Response{Text: raw.Text}
	for _, seg := range raw.Results.Segments {
		// A segment rejected for low confidence carries no tokens; the job as a
		// whole still completes, so its absence is not an error here.
		for _, r := range seg.Results {
			tokens := make([]Token, len(r.Tokens))
			for i, t := range r.Tokens {
				tokens[i] = Token{
					Written:    t.Written,
					Spoken:     t.Spoken,
					Confidence: t.Confidence,
					StartTime:  t.StartTime / 1000.0,
					EndTime:    t.EndTime / 1000.0,
				}
			}
			out.Results = append(out.Results, Result{Text: r.Text, Tokens: tokens})
		}
	}
	return out, nil
}

// internal JSON types for the asynchronous interface.
type asyncSubmitJSON struct {
	SessionID string `json:"sessionid"`
	Code      string `json:"code"`
	Message   string `json:"message"`
}

type asyncStatusJSON struct {
	Status       AsyncStatus       `json:"status"`
	AudioSize    int64             `json:"audio_size"`
	AudioMD5     string            `json:"audio_md5"`
	ErrorMessage string            `json:"error_message"`
	Text         string            `json:"text"`
	Results      *asyncResultsJSON `json:"results"`
}

type asyncResultsJSON struct {
	Code     string             `json:"code"`
	Message  string             `json:"message"`
	Segments []asyncSegmentJSON `json:"segments"`
}

type asyncSegmentJSON struct {
	Code    string      `json:"code"`
	Message string      `json:"message"`
	Results []apiResult `json:"results"`
}
