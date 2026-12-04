package cli

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// openAsAnOlderClient opens a transfer at the relay the way the clients
// that speak version 1 do, naming no version and sending no encapsulation
// key, and returns a code for it.
func openAsAnOlderClient(t *testing.T, server string) string {
	t.Helper()
	random := func() string {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	id := random()
	body, err := json.Marshal(map[string]string{"transfer_id": id, "offer": random()})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(server+"/api/v1/transfers", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var opened struct {
		Nameplate   int    `json:"nameplate"`
		SenderToken string `json:"sender_token"`
	}
	if err := json.UnmarshalRead(resp.Body, &opened); err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("an older client's transfer: status %d, %v", resp.StatusCode, err)
	}
	t.Cleanup(func() {
		req, _ := http.NewRequest(http.MethodDelete, server+"/api/v1/transfers/"+id, nil)
		req.Header.Set("Authorization", "Bearer "+opened.SenderToken)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	})
	return fmt.Sprintf("%d-acid-rocket", opened.Nameplate)
}

// A code from a device that still speaks version 1 of the hand-over cannot
// be used, and receive says whose turn it is to update.
func TestReceiveSaysThatTheSenderIsOutOfDate(t *testing.T) {
	srv := fakeServer(t)
	server := "--server=" + srv.URL
	code := openAsAnOlderClient(t, srv.URL)

	stdout, stderr, exit := runCLI(t, "", "receive", code, server, "--yes")
	want := "secretli: the sender's secretli is out of date; ask them to update it, or to reload the page in a browser, and to send a new code\n"
	if exit != ExitError || stdout != "" || stderr != want {
		t.Errorf("receive: exit %d, stdout %q, stderr %q", exit, stdout, stderr)
	}

	stdout, _, exit = runCLI(t, "", "receive", code, server, "--link", "--json")
	var failed struct {
		Error string `json:"error"`
		Code  int    `json:"code"`
	}
	if err := json.Unmarshal([]byte(stdout), &failed); err != nil || exit != ExitError || failed.Code != ExitError || !strings.Contains(failed.Error, "the sender's secretli is out of date") {
		t.Errorf("receive --json: exit %d, stdout %q", exit, stdout)
	}
}

// A relay that has moved on to a later version of the hand-over says so in
// the details of a 400. send and receive then say what to do in their own
// words, not the relay's.
func TestSendAndReceiveSayThatThisSecretliIsTooOld(t *testing.T) {
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"the relay's own words","details":{"reason":"client_too_old"}}`)
	}))
	t.Cleanup(relay.Close)

	stdout, stderr, exit := runCLI(t, "", "receive", "7-acid-rocket", "--server="+relay.URL, "--yes")
	want := "secretli: this secretli is too old to receive with this code; update it (with Homebrew: brew upgrade secretli) and try the code again\n"
	if exit != ExitError || stdout != "" || stderr != want {
		t.Errorf("receive: exit %d, stdout %q, stderr %q", exit, stdout, stderr)
	}

	// No code is shown for a transfer the relay did not open.
	stdout, stderr, exit = runCLI(t, "", "send", relay.URL+"/s#"+strings.Repeat("A", 43))
	want = "secretli: this secretli is too old to send with a code; update it (with Homebrew: brew upgrade secretli) and run send again\n"
	if exit != ExitError || stdout != "" || stderr != want {
		t.Errorf("send: exit %d, stdout %q, stderr %q", exit, stdout, stderr)
	}
}
