package cli

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A code from a device that is behind cannot be used, and receive says
// whose turn it is to update when the relay names that reason.
func TestReceiveSaysThatTheSenderIsOutOfDate(t *testing.T) {
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"the relay's own words","details":{"reason":"peer_too_old"}}`)
	}))
	t.Cleanup(relay.Close)
	server := "--server=" + relay.URL
	code := "7-acid-rocket"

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
