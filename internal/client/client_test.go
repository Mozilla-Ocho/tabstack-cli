package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNewTrimsTrailingSlash(t *testing.T) {
	c := New("k", "https://api.example/v1/")
	if c.baseURL != "https://api.example/v1" {
		t.Errorf("baseURL = %q, want no trailing slash", c.baseURL)
	}
}

func TestWithTimeout(t *testing.T) {
	c := New("k", "https://x", WithTimeout(5*time.Second))
	if c.timeout != 5*time.Second {
		t.Errorf("timeout = %v", c.timeout)
	}
	if c.http.Timeout != 0 {
		t.Errorf("shared http.Client.Timeout = %v, want 0 so streams are untimed", c.http.Timeout)
	}
	if got := c.timedHTTP().Timeout; got != 5*time.Second {
		t.Errorf("timedHTTP().Timeout = %v", got)
	}
}

func TestTimeoutAppliesToJSONNotStreams(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/research" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			time.Sleep(150 * time.Millisecond)
			_, _ = io.WriteString(w, "event: complete\ndata: {\"report\":\"ok\"}\n\n")
			return
		}
		time.Sleep(150 * time.Millisecond)
		_, _ = io.WriteString(w, `{"content":"x"}`)
	}))
	t.Cleanup(srv.Close)
	c := New("k", srv.URL, WithTimeout(50*time.Millisecond), WithRetry(0, 0))

	if _, _, err := c.ExtractMarkdown(context.Background(), ExtractMarkdownRequest{URL: "https://e"}); err == nil {
		t.Error("ExtractMarkdown: want a timeout error, got nil")
	}

	var got []string
	err := c.Research(context.Background(), ResearchRequest{Query: "q"}, func(e Event) error {
		got = append(got, e.Name)
		return nil
	})
	if err != nil {
		t.Fatalf("Research outlived the timeout and should still succeed: %v", err)
	}
	if len(got) != 1 || got[0] != "complete" {
		t.Errorf("events = %v, want [complete]", got)
	}
}

func TestNewRequestHeaders(t *testing.T) {
	c := New("secret", "https://api.example")
	req, err := c.newRequest(context.Background(), "/extract/json", map[string]string{"a": "b"})
	if err != nil {
		t.Fatal(err)
	}
	if req.Method != http.MethodPost {
		t.Errorf("method = %s", req.Method)
	}
	if req.URL.String() != "https://api.example/extract/json" {
		t.Errorf("url = %s", req.URL.String())
	}
	if got := req.Header.Get("Authorization"); got != "Bearer secret" {
		t.Errorf("Authorization = %q", got)
	}
	if got := req.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q", got)
	}
	body, _ := io.ReadAll(req.Body)
	if strings.TrimSpace(string(body)) != `{"a":"b"}` {
		t.Errorf("body = %q", body)
	}
}

func TestNewRequestNilBody(t *testing.T) {
	c := New("k", "https://x")
	req, err := c.newRequest(context.Background(), "/p", nil)
	if err != nil {
		t.Fatal(err)
	}
	if req.Body != nil {
		t.Error("expected nil body")
	}
}

// newTestClient wires a Client at a test server's URL.
func newTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return New("test-key", srv.URL)
}

func TestExtractMarkdownSuccess(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/extract/markdown" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("missing bearer")
		}
		_, _ = io.WriteString(w, `{"content":"# Hi","url":"https://e","metadata":{"title":"T"}}`)
	})

	resp, _, err := c.ExtractMarkdown(context.Background(), ExtractMarkdownRequest{URL: "https://e"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "# Hi" {
		t.Errorf("Content = %q", resp.Content)
	}
	if resp.Metadata == nil || resp.Metadata.Title != "T" {
		t.Errorf("Metadata = %+v", resp.Metadata)
	}
}

func TestExtractJSONReturnsRaw(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"any":"shape","n":[1,2]}`)
	})
	raw, _, err := c.ExtractJSON(context.Background(), ExtractJSONRequest{
		URL:        "https://e",
		JSONSchema: json.RawMessage(`{"type":"object"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"any":"shape","n":[1,2]}` {
		t.Errorf("raw = %s", raw)
	}
}

func TestAPIErrorDecoding(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"bad schema"}`)
	})
	_, _, err := c.ExtractJSON(context.Background(), ExtractJSONRequest{URL: "https://e"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusBadRequest {
		t.Errorf("StatusCode = %d", apiErr.StatusCode)
	}
	if apiErr.Message != "bad schema" {
		t.Errorf("Message = %q", apiErr.Message)
	}
}

func TestAPIErrorPlainBody(t *testing.T) {
	// Non-JSON error body: the whole trimmed body becomes the message.
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "  upstream exploded  ")
	})
	_, _, err := c.ExtractMarkdown(context.Background(), ExtractMarkdownRequest{URL: "x"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v", err)
	}
	if apiErr.Message != "upstream exploded" {
		t.Errorf("Message = %q", apiErr.Message)
	}
}

// TestAPIErrorMessage covers the rendered shape: the greppable core, the
// status-specific guidance, and the trace id.
//
// Two properties matter beyond the wording. The literal "api error (NNN):"
// substring must survive, because that is what anything parsing stderr today
// matches on. And the message must not *start* with "api": fang title-cases the
// first word of a rendered error, which is what turned it into "Api error" and
// silently broke that same grep.
func TestAPIErrorMessage(t *testing.T) {
	cases := []struct {
		name        string
		err         APIError
		wantSubstrs []string
		notSubstrs  []string
	}{
		{
			name:        "message and status",
			err:         APIError{StatusCode: 400, Message: "nope"},
			wantSubstrs: []string{"api error (400): nope"},
		},
		{
			name:        "no message",
			err:         APIError{StatusCode: 503},
			wantSubstrs: []string{"api error: status 503"},
		},
		{
			name:        "401 points at re-authentication",
			err:         APIError{StatusCode: 401, Message: "Unauthorized"},
			wantSubstrs: []string{"api error (401): Unauthorized", "The key may be revoked or expired", "tabstack auth login", "tabstack auth status"},
		},
		{
			name:        "403 points at org scoping",
			err:         APIError{StatusCode: 403, Message: "Forbidden"},
			wantSubstrs: []string{"api error (403): Forbidden", "different organisation", "--org"},
			notSubstrs:  []string{"auth login"},
		},
		{
			name:        "429 with a server wait",
			err:         APIError{StatusCode: 429, Message: "Too Many Requests", RetryAfter: 30 * time.Second},
			wantSubstrs: []string{"api error (429): Too Many Requests (retry after 30s)"},
		},
		{
			name:        "trace id present",
			err:         APIError{StatusCode: 500, Message: "boom", TraceID: "abc-123"},
			wantSubstrs: []string{"api error (500): boom", "(trace id abc-123)"},
		},
		{
			name:        "trace id absent leaves no empty parens",
			err:         APIError{StatusCode: 500, Message: "boom"},
			wantSubstrs: []string{"api error (500): boom"},
			notSubstrs:  []string{"trace id"},
		},
		{
			name:        "a 404 gets no invented guidance",
			err:         APIError{StatusCode: 404, Message: "Not Found"},
			wantSubstrs: []string{"api error (404): Not Found"},
			notSubstrs:  []string{"Rate limited", "organisation", "auth login"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.err.Error()
			for _, want := range tc.wantSubstrs {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in %q", want, got)
				}
			}
			for _, no := range tc.notSubstrs {
				if strings.Contains(got, no) {
					t.Errorf("unexpected %q in %q", no, got)
				}
			}
		})
	}
}

// TestDecodeErrorCapturesHeaders checks the trace id is read off the response
// rather than only being reachable under --debug. Retry-After is covered by the
// retry tests: send sets RetryAfter once retries are spent.
func TestDecodeErrorCapturesHeaders(t *testing.T) {
	cases := []struct {
		name      string
		headers   map[string]string
		wantTrace string
	}{
		{
			name:      "trace only",
			headers:   map[string]string{"X-Trace-Id": "trace-xyz"},
			wantTrace: "trace-xyz",
		},
		{name: "neither"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"slow down"}`)
			}))
			defer srv.Close()

			c := New("k", srv.URL)
			_, err := c.doJSON(context.Background(), "/x", nil, nil)

			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("err = %v, want *APIError", err)
			}
			if apiErr.TraceID != tc.wantTrace {
				t.Errorf("TraceID = %q, want %q", apiErr.TraceID, tc.wantTrace)
			}
			if apiErr.Message != "slow down" {
				t.Errorf("Message = %q", apiErr.Message)
			}
		})
	}
}

func TestStreamingEndpoint(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("Accept = %q", r.Header.Get("Accept"))
		}
		_, _ = io.WriteString(w, "event: phase\ndata: {\"phase\":\"search\"}\n\n"+
			"event: complete\ndata: {\"success\":true}\n\n")
	})

	var names []string
	err := c.Research(context.Background(), ResearchRequest{Query: "q"}, func(e Event) error {
		names = append(names, e.Name)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 2 || names[0] != "phase" || names[1] != "complete" {
		t.Errorf("events = %v", names)
	}
}

func TestStreamingNon2xxIsAPIError(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"no key"}`)
	})
	err := c.Automate(context.Background(), AutomateRequest{Task: "t"}, func(e Event) error {
		t.Fatal("callback should not run on error status")
		return nil
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("err = %v, want 401 APIError", err)
	}
}

func TestAutomateInputRequestBody(t *testing.T) {
	var gotBody []byte
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"status":"accepted"}`)
	})

	req := AutomateInputRequest{
		Fields: []AutomateInputFieldValue{
			{Ref: "email", Value: "test@example.com"},
		},
	}
	err := c.AutomateInput(context.Background(), "req-abc", req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotBody), `"fields"`) {
		t.Errorf("body missing 'fields' key: %s", gotBody)
	}
	if strings.Contains(string(gotBody), `"data"`) {
		t.Errorf("body still contains old 'data' key: %s", gotBody)
	}
}

func TestAutomateInputCancelled(t *testing.T) {
	var gotBody []byte
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"status":"accepted"}`)
	})

	if err := c.AutomateInput(context.Background(), "req-xyz", AutomateInputRequest{Cancelled: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotBody), `"cancelled":true`) {
		t.Errorf("body missing cancelled: %s", gotBody)
	}
}

func TestAutomateRequestInteractiveOmitempty(t *testing.T) {
	// Default (false) must be omitted so the server applies its own default;
	// true must be sent so the task is allowed to pause for input.
	off, err := json.Marshal(AutomateRequest{Task: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(off), "interactive") {
		t.Errorf("interactive=false should be omitted: %s", off)
	}

	on, err := json.Marshal(AutomateRequest{Task: "t", Interactive: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(on), `"interactive":true`) {
		t.Errorf("interactive=true should be present: %s", on)
	}
}

func TestAutomateInputPathEscaping(t *testing.T) {
	var gotRawPath string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		// RawPath preserves percent-encoding; Path is always decoded by the
		// stdlib router, so we must check RawPath to confirm the slashes were
		// escaped before the request was sent.
		gotRawPath = r.URL.RawPath
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"status":"accepted"}`)
	})

	_ = c.AutomateInput(context.Background(), "id/with/slashes", AutomateInputRequest{Cancelled: true})
	if strings.Contains(gotRawPath, "id/with/slashes") {
		t.Errorf("requestID slashes were not escaped: raw path = %s", gotRawPath)
	}
	if !strings.Contains(gotRawPath, "id%2Fwith%2Fslashes") {
		t.Errorf("requestID not percent-encoded in raw path: raw path = %s", gotRawPath)
	}
}

func TestContextCancellation(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := c.ExtractMarkdown(ctx, ExtractMarkdownRequest{URL: "x"})
	if err == nil {
		t.Fatal("expected cancellation error")
	}
}
