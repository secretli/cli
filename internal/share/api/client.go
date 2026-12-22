// Package api is the HTTP client for a Secretli server: upload sessions and
// parts, metadata, retrieval sessions, range reads and deletion. It knows
// nothing about encryption; the share package drives it.
package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// MaxTransientAttempts is how often a request is tried when the failure
	// looks temporary: a failed connection, rate limiting, or a server error.
	MaxTransientAttempts = 3
	// MaxPatientAttempts is the same for the requests that move a secret's
	// content: opening it, its ranges, its parts and their completion. Too
	// much would be lost with them, a one-time secret above all, to give up
	// before a changed network or a restarted server is back: with the waits
	// in between that is about half a minute.
	MaxPatientAttempts = 8
	maxRetryAfter      = 30 * time.Second
	maxBackoff         = 8 * time.Second

	headerMetadataToken = "X-Metadata-Token" //nolint:gosec // header names, not credentials
	headerBlobToken     = "X-Blob-Token"     //nolint:gosec // a header name, not a credential
	headerDeletionToken = "X-Deletion-Token" //nolint:gosec // a header name, not a credential
	headerSessionToken  = "X-Session-Token"  //nolint:gosec // a header name, not a credential
	headerSessionEnds   = "X-Session-Expires-At"
	headerRequestID     = "X-Request-ID"
	headerPartOffset    = "X-Part-Offset"
	headerPartSize      = "X-Part-Size"
	headerPartSHA256    = "X-Part-SHA256"
)

// ResponseHeaderTimeout is how long a request waits for the server's answer
// to begin, once the request is sent, body and all. The longest wait the
// server means to make is a transfer's long-poll, which it holds for 25 s.
// The answer's body takes as long as it takes. A variable, so that tests can
// shorten it.
var ResponseHeaderTimeout = 60 * time.Second

// FirstBackoff is the wait before the second attempt; it doubles from there
// up to maxBackoff. A variable, so that tests can shorten it.
var FirstBackoff = 250 * time.Millisecond

// Client talks to one Secretli server.
type Client struct {
	// BaseURL is the server's origin, such as https://secretli.app.
	BaseURL string
	// HTTP is the client used for every request. Cancellation comes from the
	// context; New gives it a transport that stops waiting for a server
	// that doesn't answer, and no limit on a whole request, so that large
	// uploads and downloads aren't cut off.
	HTTP      *http.Client
	UserAgent string
}

// New makes a client for the server at baseURL.
func New(baseURL string) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = ResponseHeaderTimeout
	return &Client{
		BaseURL:   strings.TrimRight(baseURL, "/"),
		HTTP:      &http.Client{Transport: transport, CheckRedirect: refuseRedirects},
		UserAgent: "secretli-cli",
	}
}

// refuseRedirects keeps every request at the server it was meant for. Go
// would send the token headers along to wherever a redirect points, another
// host included. A Secretli server never redirects, so the redirect itself
// comes back as the answer, and that is an error.
func refuseRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// Error is an answer the server gave that was not a success, or, with
// Status 0, no answer at all.
type Error struct {
	Status  int
	Message string
	// Code names the reason for programs, such as CodeFileTooLarge. Servers
	// from before codes leave it empty.
	Code       string
	RequestID  string
	RetryAfter string
	Details    map[string]any
	// Timeout is a request the server took and did not answer in time.
	Timeout bool
	// brokeOff is an answer that began, a success, and was cut off.
	brokeOff bool
}

// The codes the client tells apart; the server's openapi.yaml lists them all.
const (
	CodeFileTooLarge      = "file_too_large"
	CodeUploadBudgetSpent = "upload_budget_spent"
)

func (e *Error) Error() string {
	if e.Status == 0 {
		return "network error: " + e.Message
	}
	return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status)
}

// IsStatus reports whether err is a server answer with this status.
func IsStatus(err error, status int) bool {
	var apiErr *Error
	return errors.As(err, &apiErr) && apiErr.Status == status
}

// Metadata is what the server knows about a live secret.
type Metadata struct {
	EncryptedMeta string
	BlobSize      int64
	BurnAfterRead bool
	ExpiresAt     time.Time
	CreatedAt     time.Time
	// Opened is whether a recipient has opened a reusable secret.
	Opened bool
}

// Metadata fetches a secret's metadata. A secret that is gone, opened,
// deleted or expired, comes back as an *Error with status 404, the same as a
// secret that never was.
func (c *Client) Metadata(ctx context.Context, publicID, metadataToken string) (*Metadata, error) {
	var body struct {
		EncryptedMeta string `json:"encrypted_meta"`
		BlobSize      int64  `json:"blob_size"`
		BurnAfterRead bool   `json:"burn_after_read"`
		ExpiresAt     string `json:"expires_at"`
		CreatedAt     string `json:"created_at"`
		Opened        bool   `json:"opened"`
	}
	headers := http.Header{headerMetadataToken: {metadataToken}}
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/secrets/"+publicID+"/meta", headers, nil, &body); err != nil {
		return nil, err
	}
	expires, err := time.Parse(time.RFC3339, body.ExpiresAt)
	if err != nil {
		return nil, fmt.Errorf("metadata expires_at: %w", err)
	}
	created, err := time.Parse(time.RFC3339, body.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("metadata created_at: %w", err)
	}
	return &Metadata{
		EncryptedMeta: body.EncryptedMeta, BlobSize: body.BlobSize, BurnAfterRead: body.BurnAfterRead,
		ExpiresAt: expires, CreatedAt: created, Opened: body.Opened,
	}, nil
}

// RetrievalSession is a window for reading the blob. It ends 15 minutes
// after the last range was read, and with the secret at the latest.
type RetrievalSession struct {
	Token    string
	BlobSize int64
	// ExpiresAt is when it ends unless something is read from it.
	ExpiresAt     time.Time
	BurnAfterRead bool
}

// StartRetrievalSession opens a secret for reading, which ends a one-time
// secret. deletionToken, when the caller holds the owner link, marks the
// owner's own look.
//
// The client chooses the session's token. When the answer is lost on its
// way, the same request again gets the same session, rather than finding the
// one-time secret already opened, by this very client. A server from before
// that ignores the token and names its own.
func (c *Client) StartRetrievalSession(ctx context.Context, publicID, blobToken, deletionToken string) (*RetrievalSession, error) {
	var body struct {
		SessionToken  string `json:"session_token"`
		BlobSize      int64  `json:"blob_size"`
		ExpiresAt     string `json:"expires_at"`
		BurnAfterRead bool   `json:"burn_after_read"`
	}
	chosen, err := newSessionToken()
	if err != nil {
		return nil, err
	}
	headers := http.Header{headerBlobToken: {blobToken}, headerSessionToken: {chosen}}
	if deletionToken != "" {
		headers.Set(headerDeletionToken, deletionToken)
	}
	if err := c.doJSONPatiently(ctx, http.MethodPost, "/api/v1/secrets/"+publicID+"/retrieval-session", headers, &body); err != nil {
		return nil, err
	}
	expires, err := time.Parse(time.RFC3339, body.ExpiresAt)
	if err != nil {
		return nil, fmt.Errorf("session expires_at: %w", err)
	}
	return &RetrievalSession{Token: body.SessionToken, BlobSize: body.BlobSize, ExpiresAt: expires, BurnAfterRead: body.BurnAfterRead}, nil
}

// ReadRange reads bundle bytes start to end, both inclusive, within a
// session, and says when the session now ends; a server from before sessions
// moved on says nothing, which is the zero time. When the connection breaks
// off in the middle, it goes on from there.
func (c *Client) ReadRange(ctx context.Context, publicID, sessionToken string, start, end int64) ([]byte, time.Time, error) {
	var (
		data     bytes.Buffer
		ends     time.Time
		patience = patient
		size     = end - start + 1
	)
	for {
		before := int64(data.Len())
		seen, err := c.readRangeOnce(ctx, publicID, sessionToken, start+before, end, &data)
		if !seen.IsZero() {
			ends = seen
		}
		if err == nil {
			if int64(data.Len()) != size {
				return nil, ends, &Error{Status: http.StatusPartialContent, Message: "range answer has the wrong size"}
			}
			return data.Bytes(), ends, nil
		}
		if int64(data.Len())-before >= progressWorthPatience {
			patience = patient
		}
		if err := patience.wait(ctx, err); err != nil {
			return nil, ends, err
		}
	}
}

// progressWorthPatience is how much of a range has to arrive for the next
// failure to count as the first again.
const progressWorthPatience = 64 * 1024

// readRangeOnce appends what arrives of a range to data.
func (c *Client) readRangeOnce(ctx context.Context, publicID, sessionToken string, start, end int64, data *bytes.Buffer) (time.Time, error) {
	headers := http.Header{
		"Authorization": {"Bearer " + sessionToken},
		"Range":         {fmt.Sprintf("bytes=%d-%d", start, end)},
	}
	resp, err := c.once(ctx, http.MethodGet, "/api/v1/secrets/"+publicID+"/blob", headers, nil, 0, nil)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusPartialContent {
		return time.Time{}, &Error{Status: resp.StatusCode, Message: fmt.Sprintf("expected a partial content answer, got %d", resp.StatusCode), RequestID: resp.Header.Get(headerRequestID)}
	}
	ends, _ := time.Parse(time.RFC3339, resp.Header.Get(headerSessionEnds))
	want := end - start + 1
	// One byte more than asked for shows an answer that is too long.
	got, err := io.Copy(data, io.LimitReader(resp.Body, want+1))
	if ctx.Err() != nil {
		return ends, ctx.Err()
	}
	if err == nil && got < want {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		return ends, brokenOff(resp, err)
	}
	return ends, nil
}

// Delete removes a secret for everyone; it needs the owner's deletion token.
func (c *Client) Delete(ctx context.Context, publicID, metadataToken, deletionToken string) error {
	headers := http.Header{headerMetadataToken: {metadataToken}, headerDeletionToken: {deletionToken}}
	return c.doJSON(ctx, http.MethodDelete, "/api/v1/secrets/"+publicID, headers, nil, nil)
}

// UploadRequest declares a new secret: its tokens, metadata, lifetime and
// the exact size of the encrypted bundle that will be uploaded.
type UploadRequest struct {
	PublicID      string `json:"public_id"`
	MetadataToken string `json:"metadata_token"`
	BlobToken     string `json:"blob_token"`
	DeletionToken string `json:"deletion_token"`
	EncryptedMeta string `json:"encrypted_meta"`
	Expiration    string `json:"expiration"`
	BurnAfterRead bool   `json:"burn_after_read"`
	BlobSize      int64  `json:"blob_size"`
}

// UploadSession is an open multipart upload.
type UploadSession struct {
	ID        string
	Token     string
	PublicID  string
	PartSize  int64
	BlobSize  int64
	ExpiresAt time.Time
}

// StartUpload creates the upload session for a new secret.
func (c *Client) StartUpload(ctx context.Context, req UploadRequest) (*UploadSession, error) {
	var body struct {
		SessionID   string `json:"session_id"`
		UploadToken string `json:"upload_token"`
		PublicID    string `json:"public_id"`
		PartSize    int64  `json:"part_size"`
		BlobSize    int64  `json:"blob_size"`
		ExpiresAt   string `json:"expires_at"`
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encode upload request: %w", err)
	}
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/secrets/uploads", http.Header{"Content-Type": {"application/json"}}, payload, &body); err != nil {
		return nil, err
	}
	expires, err := time.Parse(time.RFC3339, body.ExpiresAt)
	if err != nil {
		return nil, fmt.Errorf("upload expires_at: %w", err)
	}
	return &UploadSession{ID: body.SessionID, Token: body.UploadToken, PublicID: body.PublicID, PartSize: body.PartSize, BlobSize: body.BlobSize, ExpiresAt: expires}, nil
}

// PartProgress hears how a part upload goes, if set. Sent is told how many
// bytes of the current attempt have gone out; Retrying, that an attempt
// failed and another will follow, whose bytes count from zero again.
type PartProgress struct {
	Sent     func(n int64)
	Retrying func()
}

// UploadPart sends one part of an upload, retrying transient failures.
func (c *Client) UploadPart(ctx context.Context, sessionID, token string, partNumber int, offset int64, data []byte, sha256Hex string, progress *PartProgress) error {
	headers := http.Header{
		"Authorization":  {"Bearer " + token},
		"Content-Type":   {"application/octet-stream"},
		headerPartOffset: {strconv.FormatInt(offset, 10)},
		headerPartSize:   {strconv.Itoa(len(data))},
		headerPartSHA256: {sha256Hex},
	}
	path := fmt.Sprintf("/api/v1/secrets/uploads/%s/parts/%d", sessionID, partNumber)
	resp, err := c.do(ctx, patient, http.MethodPut, path, headers, data, int64(len(data)), progress)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Body.Close()
}

// CompleteUpload turns the uploaded parts into the secret and returns its
// expiry. Repeating it after a lost answer gives the same result.
func (c *Client) CompleteUpload(ctx context.Context, sessionID, token string) (time.Time, error) {
	var body struct {
		ExpiresAt string `json:"expires_at"`
	}
	headers := http.Header{"Authorization": {"Bearer " + token}}
	if err := c.doJSONPatiently(ctx, http.MethodPost, "/api/v1/secrets/uploads/"+sessionID+"/complete", headers, &body); err != nil {
		return time.Time{}, err
	}
	expires, err := time.Parse(time.RFC3339, body.ExpiresAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("complete expires_at: %w", err)
	}
	return expires, nil
}

// AbortUpload releases an upload that will not be completed.
func (c *Client) AbortUpload(ctx context.Context, sessionID, token string) error {
	headers := http.Header{"Authorization": {"Bearer " + token}}
	return c.doJSON(ctx, http.MethodDelete, "/api/v1/secrets/uploads/"+sessionID, headers, nil, nil)
}

// doJSON performs a request and decodes a JSON answer into out, if out is set.
func (c *Client) doJSON(ctx context.Context, method, path string, headers http.Header, body []byte, out any) error {
	return c.exchange(ctx, brief, method, path, headers, body, out)
}

// doJSONPatiently is doJSON for the requests that move a secret's content.
// They carry no body, and repeating one gives the same answer.
func (c *Client) doJSONPatiently(ctx context.Context, method, path string, headers http.Header, out any) error {
	return c.exchange(ctx, patient, method, path, headers, nil, out)
}

func (c *Client) exchange(ctx context.Context, patience patience, method, path string, headers http.Header, body []byte, out any) error {
	for {
		err := c.exchangeOnce(ctx, method, path, headers, body, out)
		if err == nil {
			return nil
		}
		if err := patience.wait(ctx, err); err != nil {
			return err
		}
	}
}

func (c *Client) exchangeOnce(ctx context.Context, method, path string, headers http.Header, body []byte, out any) error {
	resp, err := c.once(ctx, method, path, headers, body, int64(len(body)), nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return brokenOff(resp, err)
	}
	if err := json.Unmarshal(answer, out); err != nil {
		return &Error{Status: resp.StatusCode, Message: "unreadable answer: " + err.Error(), RequestID: resp.Header.Get(headerRequestID)}
	}
	return nil
}

// brokenOff is the error for a success whose body did not arrive whole.
func brokenOff(resp *http.Response, err error) error {
	return &Error{Message: "the connection broke off: " + err.Error(), RequestID: resp.Header.Get(headerRequestID), brokeOff: true}
}

// maxAnswer is more than any JSON answer of the server takes.
const maxAnswer = 1024 * 1024

// do sends the request, retrying transient failures, and returns a response
// with a 2xx status; anything else becomes an *Error. The caller reads the
// body, and what goes wrong there is not tried again.
func (c *Client) do(ctx context.Context, patience patience, method, path string, headers http.Header, body []byte, contentLength int64, progress *PartProgress) (*http.Response, error) {
	for {
		resp, err := c.once(ctx, method, path, headers, body, contentLength, progress)
		if err == nil {
			return resp, nil
		}
		if patience.worn(err) {
			return nil, err
		}
		if progress != nil && progress.Retrying != nil {
			progress.Retrying()
		}
		if err := patience.wait(ctx, err); err != nil {
			return nil, err
		}
	}
}

// patience is how much failing one request may still do.
type patience struct {
	attempts int
	// timeouts is how many times a request the server took and did not
	// answer in time is sent again. It has had its full wait by then.
	timeouts int
	// repeats is a request that gives the same answer again, so that it can
	// be made again even after the server has carried it out.
	repeats bool
	failed  int
}

var (
	brief   = patience{attempts: MaxTransientAttempts}
	patient = patience{attempts: MaxPatientAttempts, timeouts: 1, repeats: true}
)

// worn reports whether err is final: not the kind that passes, or one too many.
func (p *patience) worn(err error) bool {
	apiErr, ok := errors.AsType[*Error](err)
	return !ok || !transient(apiErr) || p.failed+1 >= p.attempts ||
		(apiErr.Timeout && p.timeouts == 0) || (apiErr.brokeOff && !p.repeats)
}

// wait waits before the next attempt after err, or returns the error to
// give up with.
func (p *patience) wait(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if p.worn(err) {
		return err
	}
	apiErr, _ := errors.AsType[*Error](err)
	p.failed++
	if apiErr.Timeout {
		p.timeouts--
	}
	return sleep(ctx, retryDelay(p.failed, apiErr.RetryAfter))
}

func (c *Client) once(ctx context.Context, method, path string, headers http.Header, body []byte, contentLength int64, progress *PartProgress) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	// Whether the request went out tells the timeouts apart: one before it,
	// while connecting or in the TLS handshake, is a failed connection like
	// any other, and one after it is the server not answering.
	var sent atomic.Bool
	trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) { sent.Store(info.Err == nil) }}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), method, c.BaseURL+path, reader)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.ContentLength = contentLength
	if body != nil && progress != nil && progress.Sent != nil {
		// Counted from zero on every attempt, and on the transport's own
		// resend over a fresh connection too, which GetBody serves.
		counted := func() io.ReadCloser {
			progress.Sent(0)
			return io.NopCloser(&countingReader{r: bytes.NewReader(body), counted: progress.Sent})
		}
		req.Body = counted()
		req.GetBody = func() (io.ReadCloser, error) { return counted(), nil }
	}
	for name, values := range headers {
		for _, v := range values {
			req.Header.Add(name, v)
		}
	}
	requestID := newRequestID()
	req.Header.Set(headerRequestID, requestID)
	req.Header.Set("User-Agent", c.UserAgent)

	resp, err := c.HTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if noAnswer(err, sent.Load()) {
			return nil, &Error{Message: c.BaseURL + " did not answer in time", RequestID: requestID, Timeout: true}
		}
		return nil, &Error{Message: err.Error(), RequestID: requestID}
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	apiErr := &Error{Status: resp.StatusCode, Message: fmt.Sprintf("request failed (%d)", resp.StatusCode), RetryAfter: resp.Header.Get("Retry-After")}
	if id := resp.Header.Get(headerRequestID); id != "" {
		apiErr.RequestID = id
	} else {
		apiErr.RequestID = requestID
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		// Where it points is the server's text, and of no use: it isn't followed.
		apiErr.Message = c.BaseURL + " answered with a redirect, which secretli does not follow"
		return nil, apiErr
	}
	var payload struct {
		Error   string         `json:"error"`
		Code    string         `json:"code"`
		Details map[string]any `json:"details"`
	}
	if err := json.UnmarshalRead(io.LimitReader(resp.Body, 64*1024), &payload); err == nil {
		if payload.Error != "" {
			apiErr.Message = payload.Error
		}
		apiErr.Code = payload.Code
		apiErr.Details = payload.Details
	}
	return nil, apiErr
}

// noAnswer reports whether err is a timeout after the request was sent:
// ResponseHeaderTimeout running out. The transport's other timeouts, for
// connecting and the TLS handshake, come before the request goes out.
func noAnswer(err error, sent bool) bool {
	netErr, ok := errors.AsType[net.Error](err)
	return sent && ok && netErr.Timeout()
}

// transient is a failure that may pass: a connection that failed, timeouts
// included, rate limiting, or a server error. Client errors are final. How
// often a timeout is worth another try is the patience's to say: the server
// took the request and has had its full wait already.
func transient(err *Error) bool {
	return err.Status == 0 || err.Status == http.StatusTooManyRequests || err.Status >= 500
}

func retryDelay(attempt int, retryAfter string) time.Duration {
	if retryAfter != "" {
		if seconds, err := strconv.Atoi(retryAfter); err == nil && seconds >= 0 {
			return min(time.Duration(seconds)*time.Second, maxRetryAfter)
		}
	}
	return min(FirstBackoff<<(attempt-1), maxBackoff)
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// newSessionToken is a retrieval session's token, 32 random bytes.
func newSessionToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("session token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "req-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// countingReader tells how much of a request body the transport has taken,
// which is about what has gone out: it reads the body as it writes it.
type countingReader struct {
	r       io.Reader
	n       int64
	counted func(n int64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.n += int64(n)
		c.counted(c.n)
	}
	return n, err
}
