package api_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/secretli/cli/internal/share/api"
)

// shortBackoff keeps the waits between attempts out of the tests.
func shortBackoff(t *testing.T) {
	t.Helper()
	before := api.FirstBackoff
	api.FirstBackoff = time.Millisecond
	t.Cleanup(func() { api.FirstBackoff = before })
}

// breakOff ends an answer in the middle, as a lost connection does.
func breakOff(w http.ResponseWriter) {
	w.(http.Flusher).Flush()
	panic(http.ErrAbortHandler)
}

// A range whose connection breaks off goes on where it stopped, and as often
// as it takes while something still arrives.
func TestARangeGoesOnWhereItBrokeOff(t *testing.T) {
	shortBackoff(t)
	content := bytes.Repeat([]byte("0123456789abcdef"), 128*1024) // 2 MiB
	const breaks, each = api.MaxPatientAttempts + 4, 128 * 1024
	ends := time.Date(2026, 12, 22, 12, 15, 0, 0, time.UTC)
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Header.Get("Range"))
		var start, end int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			t.Error(err)
		}
		w.Header().Set("X-Session-Expires-At", ends.Add(time.Duration(len(asked))*time.Minute).Format(time.RFC3339))
		w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		if len(asked) <= breaks {
			_, _ = w.Write(content[start : start+each])
			breakOff(w)
		}
		_, _ = w.Write(content[start : end+1])
	}))
	t.Cleanup(srv.Close)

	data, until, err := api.New(srv.URL).ReadRange(context.Background(), "id", "session", 5, int64(len(content)-1))
	if err != nil || !bytes.Equal(data, content[5:]) {
		t.Fatalf("read %d bytes, %v; want the %d there are", len(data), err, len(content)-5)
	}
	if want := ends.Add(time.Duration(breaks+1) * time.Minute); !until.Equal(want) {
		t.Errorf("the session ends at %s, want what the last answer said, %s", until, want)
	}
	if want := fmt.Sprintf("bytes=%d-%d", 5+each, len(content)-1); len(asked) != breaks+1 || asked[1] != want {
		t.Errorf("asked %d times, the second time for %s; want %d times and %s", len(asked), asked[1], breaks+1, want)
	}
}

// When nothing arrives any more, it gives up after a while.
func TestARangeThatNeverArrivesIsGivenUp(t *testing.T) {
	shortBackoff(t)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusPartialContent)
		breakOff(w)
	}))
	t.Cleanup(srv.Close)
	_, _, err := api.New(srv.URL).ReadRange(context.Background(), "id", "session", 0, 99)
	if err == nil || !strings.Contains(err.Error(), "broke off") || requests.Load() != api.MaxPatientAttempts {
		t.Errorf("asked %d times, %v", requests.Load(), err)
	}
}

// An answer longer than the range is wrong, and no reason to ask again.
func TestARangeAnswerOfTheWrongSizeIsAnError(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "0123456789")
	}))
	t.Cleanup(srv.Close)
	if data, _, err := api.New(srv.URL).ReadRange(context.Background(), "id", "session", 0, 7); err == nil || requests.Load() != 1 {
		t.Errorf("read %q after %d requests, %v", data, requests.Load(), err)
	}
}

// When the answer to opening a secret is lost, the same request is sent
// again, with the same token.
func TestOpeningIsRepeatedWithTheSameToken(t *testing.T) {
	for name, lose := range map[string]func(w http.ResponseWriter, r *http.Request){
		"before the answer": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		"within the answer": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "200")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"session_token":`)
			breakOff(w)
		},
		"no answer in time": func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
	} {
		t.Run(name, func(t *testing.T) {
			shortBackoff(t)
			shortTimeout(t, 200*time.Millisecond)
			var tokens []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				token := r.Header.Get("X-Session-Token")
				tokens = append(tokens, token)
				if len(tokens) == 1 {
					lose(w, r)
					return
				}
				w.WriteHeader(http.StatusCreated)
				_, _ = fmt.Fprintf(w, `{"session_token":%q,"blob_size":7,"burn_after_read":true,"expires_at":"2026-12-22T12:15:00Z"}`, token)
			}))
			t.Cleanup(srv.Close)

			session, err := api.New(srv.URL).StartRetrievalSession(context.Background(), "id", "blob", "")
			if err != nil {
				t.Fatal(err)
			}
			if len(tokens) != 2 || len(tokens[0]) != 43 || tokens[0] != tokens[1] || session.Token != tokens[0] {
				t.Errorf("tokens sent %q, session %q", tokens, session.Token)
			}
		})
	}
}

// Every opening has a token of its own, and a server that names its own
// token instead, as those from before do, is taken at its word.
func TestTheServersSessionTokenCounts(t *testing.T) {
	var tokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokens = append(tokens, r.Header.Get("X-Session-Token"))
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"session_token":"its own","blob_size":7,"expires_at":"2026-12-22T12:15:00Z"}`)
	}))
	t.Cleanup(srv.Close)
	for range 2 {
		session, err := api.New(srv.URL).StartRetrievalSession(context.Background(), "id", "blob", "")
		if err != nil || session.Token != "its own" {
			t.Errorf("session = %+v, %v", session, err)
		}
	}
	slices.Sort(tokens)
	if len(slices.Compact(tokens)) != 2 {
		t.Errorf("two openings sent the token %q twice", tokens[0])
	}
}

// A request that does something else the second time, such as claiming a
// code, is not repeated once the server has answered it.
func TestACutOffAnswerIsNotRepeatedForEveryRequest(t *testing.T) {
	shortBackoff(t)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Length", "200")
		_, _ = io.WriteString(w, `{"transfer_id":`)
		breakOff(w)
	}))
	t.Cleanup(srv.Close)
	if _, err := api.New(srv.URL).ClaimTransfer(context.Background(), 7); err == nil || requests.Load() != 1 {
		t.Errorf("asked %d times, %v", requests.Load(), err)
	}
}

// Interrupting ends the waiting between attempts at once.
func TestInterruptingEndsTheWaiting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusServiceUnavailable)
		time.AfterFunc(50*time.Millisecond, cancel)
	}))
	t.Cleanup(srv.Close)
	started := time.Now()
	if _, _, err := api.New(srv.URL).ReadRange(ctx, "id", "session", 0, 7); !errors.Is(err, context.Canceled) || time.Since(started) > 5*time.Second {
		t.Errorf("err = %v after %s", err, time.Since(started))
	}
}

func TestErrorsCarryTheirCode(t *testing.T) {
	_, err := answering(t, http.StatusBadRequest, `{"error":"file exceeds maximum size limit","code":"file_too_large"}`).StartUpload(context.Background(), api.UploadRequest{})
	if apiErr, ok := errors.AsType[*api.Error](err); !ok || apiErr.Code != api.CodeFileTooLarge {
		t.Errorf("err = %#v", err)
	}
}
