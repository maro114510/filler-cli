package amivoice

import (
	"errors"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --- helpers ---

// newAsyncTestClient points an AsyncClient at a stub server, so no request
// leaves the machine.
func newAsyncTestClient(t *testing.T, handler http.HandlerFunc) (*AsyncClient, *httptest.Server) {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	c := &AsyncClient{
		apiKey:        "test-api-key",
		endpoint:      ts.URL,
		statusTimeout: defaultAsyncStatusTimeout,
		uploadTimeout: defaultAsyncUploadTimeout,
		httpClient:    ts.Client(),
	}
	return c, ts
}

// recording reads one of the captured responses under testdata/recordings.
// Replaying a recording keeps the tests independent of a live API key.
func recording(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "recordings", name))
	if err != nil {
		t.Fatalf("read recording %s: %v", name, err)
	}
	return data
}

// multipartFields returns the submitted part names in order and the string
// values keyed by part name.
func multipartFields(t *testing.T, r *http.Request) ([]string, map[string]string) {
	t.Helper()
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") {
		t.Fatalf("expected multipart content type, got %q", r.Header.Get("Content-Type"))
	}
	values := map[string]string{}
	var order []string
	mr := multipart.NewReader(r.Body, params["boundary"])
	for {
		part, err := mr.NextPart()
		if err != nil {
			break
		}
		name := part.FormName()
		order = append(order, name)
		buf := make([]byte, 4096)
		n, _ := part.Read(buf)
		values[name] = string(buf[:n])
		if err := part.Close(); err != nil {
			break
		}
	}
	return order, values
}

// sparseAudio writes a file of exactly size bytes without filling the disk.
func sparseAudio(t *testing.T, size int64) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "audio*.wav")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return f.Name()
}

// --- constructor ---

func TestNewAsync_Defaults(t *testing.T) {
	c := NewAsync("test-key")
	if c.endpoint != defaultAsyncBaseURL {
		t.Errorf("endpoint = %q, want %q", c.endpoint, defaultAsyncBaseURL)
	}
	if c.statusTimeout <= 0 || c.uploadTimeout <= 0 {
		t.Errorf("budgets = status %v, upload %v, want both positive", c.statusTimeout, c.uploadTimeout)
	}
}

// --- Submit ---

func TestSubmit_SendsLogOptOutByDefault(t *testing.T) {
	var gotPath, gotMethod, gotD string

	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		_, fields := multipartFields(t, r)
		gotD = fields["d"]
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(recording(t, "submit_ok.json"))
	})

	sessionID, err := c.Submit(writeTempAudio(t, ".wav"), Options{GrammarFileNames: "-a-general", KeepFillerToken: 1})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if sessionID != "01838d9535080a304474a07f" {
		t.Errorf("session id = %q, want %q", sessionID, "01838d9535080a304474a07f")
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", gotMethod)
	}
	if gotPath != asyncPathRecognitions {
		t.Errorf("path = %q, want %q", gotPath, asyncPathRecognitions)
	}
	if !strings.Contains(gotD, "loggingOptOut=True") {
		t.Errorf("d = %q, want loggingOptOut=True", gotD)
	}
}

func TestSubmit_KeepOmitsLogOptOut(t *testing.T) {
	var gotD string

	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, fields := multipartFields(t, r)
		gotD = fields["d"]
		_, _ = w.Write(recording(t, "submit_ok.json"))
	})

	_, err := c.Submit(writeTempAudio(t, ".wav"), Options{
		GrammarFileNames: "-a-general",
		LogRetention:     LogRetentionKeep,
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if strings.Contains(gotD, "loggingOptOut") {
		t.Errorf("d = %q, must not carry loggingOptOut when the caller keeps the audio", gotD)
	}
}

func TestSubmit_UnknownRetentionRejectedBeforeSending(t *testing.T) {
	called := false
	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		called = true
	})

	_, err := c.Submit(writeTempAudio(t, ".wav"), Options{GrammarFileNames: "-a-general", LogRetention: LogRetention(99)})
	if err == nil {
		t.Fatal("expected error for unknown log retention, got nil")
	}
	if called {
		t.Error("no request may be sent when the log retention is unknown")
	}
}

func TestSubmit_AudioPartIsLast(t *testing.T) {
	var order []string

	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		order, _ = multipartFields(t, r)
		_, _ = w.Write(recording(t, "submit_ok.json"))
	})

	if _, err := c.Submit(writeTempAudio(t, ".wav"), Options{GrammarFileNames: "-a-general"}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if len(order) == 0 {
		t.Fatal("no multipart parts found")
	}
	if last := order[len(order)-1]; last != "a" {
		t.Errorf("last multipart part = %q, want \"a\"", last)
	}
}

func TestSubmit_EncodesParameterValues(t *testing.T) {
	var gotD string

	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, fields := multipartFields(t, r)
		gotD = fields["d"]
		_, _ = w.Write(recording(t, "submit_ok.json"))
	})

	if _, err := c.Submit(writeTempAudio(t, ".wav"), Options{GrammarFileNames: "-a-general extra"}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if !strings.Contains(gotD, "grammarFileNames=-a-general%20extra") {
		t.Errorf("d = %q, want the space in the engine name encoded as %%20", gotD)
	}
}

func TestSubmit_RejectedResponseIsAPIError(t *testing.T) {
	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(recording(t, "submit_rejected.json"))
	})

	_, err := c.Submit(writeTempAudio(t, ".wav"), Options{GrammarFileNames: "-a-general"})
	if err == nil {
		t.Fatal("expected an error when the response carries no sessionid")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %v, want *APIError", err)
	}
	if apiErr.Code != "-" {
		t.Errorf("code = %q, want \"-\"", apiErr.Code)
	}
	if !strings.Contains(apiErr.Message, "authorization") {
		t.Errorf("message = %q, want the server message preserved", apiErr.Message)
	}
}

func TestSubmit_HttpErrorIncludesStatusAndBody(t *testing.T) {
	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("invalid key"))
	})

	_, err := c.Submit(writeTempAudio(t, ".wav"), Options{GrammarFileNames: "-a-general"})
	if err == nil {
		t.Fatal("expected error on HTTP 401, got nil")
	}
	if !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "invalid key") {
		t.Errorf("error = %q, want the status and body", err.Error())
	}
}

func TestSubmit_UnsupportedExtension(t *testing.T) {
	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("no request expected for an unsupported extension")
	})

	if _, err := c.Submit(writeTempAudio(t, ".flac"), Options{GrammarFileNames: "-a-general"}); err == nil {
		t.Fatal("expected error for unsupported extension, got nil")
	}
}

// The asynchronous interface exists for recordings the synchronous one cannot
// take, so the synchronous limit must not apply here.
func TestSubmit_AudioOverSyncLimitIsAccepted(t *testing.T) {
	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, fields := multipartFields(t, r)
		if !strings.Contains(fields["d"], "loggingOptOut=True") {
			t.Errorf("d = %q, want loggingOptOut=True", fields["d"])
		}
		_, _ = w.Write(recording(t, "submit_ok.json"))
	})

	if _, err := c.Submit(sparseAudio(t, maxSyncAudioBytes+1), Options{GrammarFileNames: "-a-general"}); err != nil {
		t.Fatalf("Submit over the synchronous limit: %v", err)
	}
}

func TestSubmit_AudioOverAsyncLimitRejected(t *testing.T) {
	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("no request expected for audio over the asynchronous limit")
	})

	_, err := c.Submit(sparseAudio(t, maxAsyncAudioBytes+1), Options{GrammarFileNames: "-a-general"})
	if err == nil {
		t.Fatal("expected error above the asynchronous size limit, got nil")
	}
	if !strings.Contains(err.Error(), "asynchronous limit") {
		t.Errorf("error = %q, want it to name the asynchronous limit", err.Error())
	}
}

// --- Status ---

func TestStatus_ReportsQueuedAndProcessing(t *testing.T) {
	cases := []struct {
		name   string
		file   string
		status AsyncStatus
	}{
		{"queued", "status_queued.json", StatusQueued},
		{"processing", "status_processing.json", StatusProcessing},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write(recording(t, tc.file))
			})

			state, err := c.Status("017c25ec12c00a304474a999")
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if state.Status != tc.status {
				t.Errorf("status = %q, want %q", state.Status, tc.status)
			}
			if state.Response != nil {
				t.Error("Response must stay nil until the job completes")
			}
		})
	}
}

func TestStatus_UsesBearerWithoutKeyInQuery(t *testing.T) {
	var gotAuth, gotQuery, gotPath string

	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotQuery = r.URL.RawQuery
		gotPath = r.URL.Path
		_, _ = w.Write(recording(t, "status_queued.json"))
	})

	if _, err := c.Status("017c25ec12c00a304474a999"); err != nil {
		t.Fatalf("Status: %v", err)
	}
	if gotAuth != "Bearer test-api-key" {
		t.Errorf("Authorization = %q, want the key in a bearer header", gotAuth)
	}
	if gotQuery != "" {
		t.Errorf("query = %q, want none; the key must not travel in the URL", gotQuery)
	}
	if gotPath != asyncPathRecognitions+"/017c25ec12c00a304474a999" {
		t.Errorf("path = %q", gotPath)
	}
}

func TestStatus_CompletedFlattensSegments(t *testing.T) {
	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(recording(t, "status_completed.json"))
	})

	state, err := c.Status("017c25ec12c00a304474a999")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if state.Status != StatusCompleted {
		t.Fatalf("status = %q, want %q", state.Status, StatusCompleted)
	}
	resp := state.Response
	if resp == nil {
		t.Fatal("Response is nil for a completed job")
	}
	if resp.Text != "えーと今日はよろしくお願いします" {
		t.Errorf("text = %q", resp.Text)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("results = %d, want 2 (one per segment utterance)", len(resp.Results))
	}
	if got := resp.Results[0].Text; got != "えーと今日は" {
		t.Errorf("first text = %q", got)
	}
	tokens := resp.Results[0].Tokens
	if len(tokens) != 2 {
		t.Fatalf("tokens = %d, want 2", len(tokens))
	}
	if tokens[0].StartTime != 0.1 || tokens[0].EndTime != 0.8 {
		t.Errorf("token times = %v..%v, want 0.1..0.8 (milliseconds converted to seconds)",
			tokens[0].StartTime, tokens[0].EndTime)
	}
	if tokens[0].Spoken != "えーと" || tokens[1].Written != "今日は" {
		t.Errorf("token fields not carried over: %+v", tokens)
	}
	if got := state.AudioSize; got != 306980 {
		t.Errorf("audio size = %d, want 306980", got)
	}
}

func TestStatus_ErrorWithRejectCodeIsNoSpeech(t *testing.T) {
	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(recording(t, "status_error_rejected.json"))
	})

	state, err := c.Status("017c25ec12c00a304474a999")
	if err == nil {
		t.Fatalf("expected an error for an error status, got state %+v", state)
	}
	if !errors.Is(err, ErrNoSpeech) {
		t.Errorf("error = %v, want ErrNoSpeech so callers can tell a rejection from an outage", err)
	}
}

func TestStatus_ErrorWithOtherCodeIsAPIError(t *testing.T) {
	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(recording(t, "status_error_other.json"))
	})

	_, err := c.Status("017c25ec12c00a304474a999")
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %v, want *APIError", err)
	}
	if apiErr.Code != "^" {
		t.Errorf("code = %q, want \"^\"", apiErr.Code)
	}
}

func TestStatus_RejectsMalformedSessionID(t *testing.T) {
	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("no request expected for a malformed session id")
	})

	for _, id := range []string{"", "../../v1/recognize", "abc def", "a/b"} {
		if _, err := c.Status(id); err == nil {
			t.Errorf("Status(%q): expected an error, got nil", id)
		}
	}
}

func TestStatus_ExpiredResultIsNotFound(t *testing.T) {
	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"-","message":"not found"}`))
	})

	_, err := c.Status("017c25ec12c00a304474a999")
	if !errors.Is(err, ErrResultNotFound) {
		t.Errorf("error = %v, want ErrResultNotFound so callers can re-submit instead of polling", err)
	}
}

// --- Wait ---

func TestWait_PollsUntilCompleted(t *testing.T) {
	sequence := []string{"status_queued.json", "status_queued.json", "status_started.json", "status_processing.json", "status_completed.json"}
	i := 0

	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		file := sequence[i]
		if i < len(sequence)-1 {
			i++
		}
		_, _ = w.Write(recording(t, file))
	})

	resp, steps, err := c.Wait("017c25ec12c00a304474a999", time.Millisecond, 5*time.Second)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if resp == nil || len(resp.Results) != 2 {
		t.Fatalf("response = %+v, want 2 results", resp)
	}

	var statuses []AsyncStatus
	for _, s := range steps {
		statuses = append(statuses, s.Status)
	}
	want := []AsyncStatus{StatusQueued, StatusStarted, StatusProcessing, StatusCompleted}
	if len(statuses) != len(want) {
		t.Fatalf("steps = %v, want %v", statuses, want)
	}
	for j := range want {
		if statuses[j] != want[j] {
			t.Fatalf("steps = %v, want %v", statuses, want)
		}
	}
	for j := 1; j < len(steps); j++ {
		if steps[j].Elapsed < steps[j-1].Elapsed {
			t.Errorf("elapsed went backwards at step %d: %v", j, steps)
		}
	}
}

func TestWait_TimeoutReturnsErrAsyncTimeout(t *testing.T) {
	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(recording(t, "status_processing.json"))
	})

	_, _, err := c.Wait("017c25ec12c00a304474a999", time.Millisecond, 20*time.Millisecond)
	if !errors.Is(err, ErrAsyncTimeout) {
		t.Errorf("error = %v, want ErrAsyncTimeout", err)
	}
}

func TestWait_ErrorStatusIsReturned(t *testing.T) {
	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(recording(t, "status_error_rejected.json"))
	})

	_, _, err := c.Wait("017c25ec12c00a304474a999", time.Millisecond, 5*time.Second)
	if !errors.Is(err, ErrNoSpeech) {
		t.Errorf("error = %v, want ErrNoSpeech", err)
	}
}

// A poll interval longer than the timeout must still spend the whole window
// before giving up, rather than expiring on the first queued answer.
func TestWait_UsesTheWholeTimeoutWithALongInterval(t *testing.T) {
	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(recording(t, "status_queued.json"))
	})

	start := time.Now()
	_, _, err := c.Wait("017c25ec12c00a304474a999", time.Hour, 80*time.Millisecond)
	elapsed := time.Since(start)

	if !errors.Is(err, ErrAsyncTimeout) {
		t.Fatalf("error = %v, want ErrAsyncTimeout", err)
	}
	if elapsed < 60*time.Millisecond {
		t.Errorf("gave up after %v, want it to wait the requested 80ms", elapsed)
	}
}

// A status read that hangs must be cut off by the wait's remaining time, not
// by the longer status budget.
func TestWait_BoundsEachPollByRemainingTime(t *testing.T) {
	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		_, _ = w.Write(recording(t, "status_processing.json"))
	})

	start := time.Now()
	_, _, err := c.Wait("017c25ec12c00a304474a999", time.Millisecond, 100*time.Millisecond)
	elapsed := time.Since(start)

	if !errors.Is(err, ErrAsyncTimeout) {
		t.Fatalf("error = %v, want ErrAsyncTimeout", err)
	}
	if elapsed > time.Second {
		t.Errorf("Wait took %v, want it bounded by its 100ms timeout", elapsed)
	}
}

// --- upload budget ---

// The upload must not inherit the short status budget: a long recording takes
// far longer to send than a status read takes to answer.
func TestSubmit_HasItsOwnUploadBudget(t *testing.T) {
	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
		_, _ = w.Write(recording(t, "submit_ok.json"))
	})
	c.uploadTimeout = time.Second
	c.statusTimeout = 5 * time.Millisecond

	if _, err := c.Submit(writeTempAudio(t, ".wav"), Options{GrammarFileNames: "-a-general"}); err != nil {
		t.Fatalf("Submit: %v, want the upload to outlive the status budget", err)
	}
}

func TestSubmit_UploadTimeoutStopsTheRequest(t *testing.T) {
	c, _ := newAsyncTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
		_, _ = w.Write(recording(t, "submit_ok.json"))
	})
	c.uploadTimeout = 20 * time.Millisecond

	if _, err := c.Submit(writeTempAudio(t, ".wav"), Options{GrammarFileNames: "-a-general"}); err == nil {
		t.Fatal("expected the upload to be stopped by its own timeout, got nil")
	}
}

func TestNewAsync_HasNoWholeRequestTimeout(t *testing.T) {
	c := NewAsync("test-key")
	if c.httpClient.Timeout != 0 {
		t.Errorf("httpClient.Timeout = %v, want 0 so each phase keeps its own budget", c.httpClient.Timeout)
	}
	if c.statusTimeout >= c.uploadTimeout {
		t.Errorf("status budget %v must be shorter than upload budget %v", c.statusTimeout, c.uploadTimeout)
	}
}
