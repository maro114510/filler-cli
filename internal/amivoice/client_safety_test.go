package amivoice

import (
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// syncAudioLimitBytes is the size limit AmiVoice publishes for the
// synchronous HTTP interface.
const syncAudioLimitBytes int64 = 16_777_215

const noSpeechResponseJSON = `{"results":[],"text":"","code":"o","message":"no speech was detected"}`

// recordedRequest captures what the client sent so a test can assert on the
// request it produced instead of on the client's internals.
type recordedRequest struct {
	calls int
	path  string
	d     string
	err   error
}

func newRecordingClient(t *testing.T, responseBody string) (*Client, *recordedRequest) {
	t.Helper()
	rec := &recordedRequest{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.calls++
		rec.path = r.URL.Path
		rec.d, rec.err = formField(r, "d")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(responseBody))
	}))
	t.Cleanup(ts.Close)
	c := &Client{apiKey: "test-api-key", endpoint: ts.URL, httpClient: ts.Client()}
	return c, rec
}

func formField(r *http.Request, name string) (string, error) {
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return "", err
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	for {
		part, err := mr.NextPart()
		if err != nil {
			return "", err
		}
		if part.FormName() != name {
			continue
		}
		body, err := io.ReadAll(part)
		return string(body), err
	}
}

func writeTempAudioOfSize(t *testing.T, size int64) string {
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

func TestSend_DefaultSendsToLogOptOutPath(t *testing.T) {
	c, rec := newRecordingClient(t, validResponseJSON)
	path := writeTempAudio(t, ".wav")

	if _, err := c.Send(path, Options{GrammarFileNames: "-a-general", KeepFillerToken: 1}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if want := "/v1/nolog/recognize"; rec.path != want {
		t.Errorf("request path = %q, want %q", rec.path, want)
	}
}

func TestSend_ExplicitLogRetentionKeepSendsToRetainedPath(t *testing.T) {
	c, rec := newRecordingClient(t, validResponseJSON)
	path := writeTempAudio(t, ".wav")

	opts := Options{GrammarFileNames: "-a-general", KeepFillerToken: 1, LogRetention: LogRetentionKeep}
	if _, err := c.Send(path, opts); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if want := "/v1/recognize"; rec.path != want {
		t.Errorf("request path = %q, want %q", rec.path, want)
	}
}

func TestSend_UnknownLogRetentionIsRejectedBeforeAnyRequest(t *testing.T) {
	c, rec := newRecordingClient(t, validResponseJSON)
	path := writeTempAudio(t, ".wav")

	opts := Options{GrammarFileNames: "-a-general", KeepFillerToken: 1, LogRetention: LogRetention(99)}
	_, err := c.Send(path, opts)
	if err == nil {
		t.Fatal("expected error for an unknown log retention, got nil")
	}
	if rec.calls != 0 {
		t.Errorf("server received %d requests, want 0", rec.calls)
	}
}

func TestSend_PercentEncodesGrammarFileNameValues(t *testing.T) {
	c, rec := newRecordingClient(t, validResponseJSON)
	path := writeTempAudio(t, ".wav")

	opts := Options{GrammarFileNames: "-a-general+専門 用語&x", KeepFillerToken: 1}
	if _, err := c.Send(path, opts); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if rec.err != nil {
		t.Fatalf("read d field: %v", rec.err)
	}
	want := "grammarFileNames=-a-general%2B%E5%B0%82%E9%96%80%20%E7%94%A8%E8%AA%9E%26x keepFillerToken=1"
	if rec.d != want {
		t.Errorf("d = %q, want %q", rec.d, want)
	}
}

func TestSend_RejectsAudioOverSyncLimitBeforeAnyRequest(t *testing.T) {
	c, rec := newRecordingClient(t, validResponseJSON)
	path := writeTempAudioOfSize(t, syncAudioLimitBytes+1)

	_, err := c.Send(path, Options{GrammarFileNames: "-a-general", KeepFillerToken: 1})
	if err == nil {
		t.Fatal("expected error for audio over the synchronous limit, got nil")
	}
	if !strings.Contains(err.Error(), "asynchronous") {
		t.Errorf("error should point at the asynchronous interface, got %q", err.Error())
	}
	if rec.calls != 0 {
		t.Errorf("server received %d requests, want 0", rec.calls)
	}
}

func TestSend_AcceptsAudioAtSyncLimit(t *testing.T) {
	c, rec := newRecordingClient(t, validResponseJSON)
	path := writeTempAudioOfSize(t, syncAudioLimitBytes)

	if _, err := c.Send(path, Options{GrammarFileNames: "-a-general", KeepFillerToken: 1}); err != nil {
		t.Fatalf("Send at the limit: %v", err)
	}
	if rec.calls != 1 {
		t.Errorf("server received %d requests, want 1", rec.calls)
	}
}

func TestSend_NoSpeechCodeReturnsErrNoSpeech(t *testing.T) {
	c, _ := newRecordingClient(t, noSpeechResponseJSON)
	path := writeTempAudio(t, ".wav")

	_, err := c.Send(path, Options{GrammarFileNames: "-a-general", KeepFillerToken: 1})
	if err == nil {
		t.Fatal("expected an error for code o, got nil")
	}
	if !errors.Is(err, ErrNoSpeech) {
		t.Errorf("error = %v, want it to match ErrNoSpeech", err)
	}
}

func TestSend_OtherCodesReturnAPIError(t *testing.T) {
	body := `{"results":[],"text":"","code":"-","message":"received illegal service authorization"}`
	c, _ := newRecordingClient(t, body)
	path := writeTempAudio(t, ".wav")

	_, err := c.Send(path, Options{GrammarFileNames: "-a-general", KeepFillerToken: 1})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %v, want *APIError", err)
	}
	if apiErr.Code != "-" {
		t.Errorf("APIError.Code = %q, want %q", apiErr.Code, "-")
	}
	if errors.Is(err, ErrNoSpeech) {
		t.Error("a failure code must not match ErrNoSpeech")
	}
}
