package cli

import (
	"encoding/json/v2"
	"regexp"
	"strings"
	"testing"
	"time"
)

// firstLine waits until the running command printed a whole line on stdout.
func firstLine(t *testing.T, r *running) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if out := r.stdout(); strings.Contains(out, "\n") {
			line, _, _ := strings.Cut(out, "\n")
			return line
		}
		select {
		case code := <-r.done:
			t.Fatalf("exited %d before printing a line; stderr %q", code, r.stderr())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("no line on stdout; stderr %q", r.stderr())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// shareWithCode starts secretli share --code and waits for the code. link
// is the link to hand out, read from what share says on stderr.
func shareWithCode(t *testing.T, stdin string, args ...string) (sender *running, code, link string) {
	t.Helper()
	sender = startCLI(t, stdin, append([]string{"share", "--code"}, args...)...)
	code = firstLine(t, sender)
	owner := regexp.MustCompile(`https?://\S+/s#\S+`).FindString(sender.stderr())
	if owner == "" {
		t.Fatalf("no link in %q", sender.stderr())
	}
	link, _, _ = strings.Cut(owner, "!")
	return sender, code, link
}

func exitOf(t *testing.T, r *running) int {
	t.Helper()
	select {
	case code := <-r.done:
		return code
	case <-time.After(10 * time.Second):
		t.Fatal("still running")
	}
	return -1
}

func TestShareAndReceiveWithACode(t *testing.T) {
	srv := fakeServer(t)
	server := "--server=" + srv.URL

	sender, transferCode, _ := shareWithCode(t, "the launch code\n", server)
	if !regexp.MustCompile(`^[1-9][0-9]{0,2}-[a-z]+-[a-z]+$`).MatchString(transferCode) {
		t.Fatalf("code = %q", transferCode)
	}
	if !strings.Contains(sender.stderr(), "/c and type the code") || !strings.Contains(sender.stderr(), "secretli receive "+transferCode) {
		t.Errorf("share stderr = %q", sender.stderr())
	}

	// Typed loosely, in parts.
	parts := strings.Split(strings.ToUpper(transferCode), "-")
	stdout, stderr, code := runCLI(t, "", "receive", parts[0], parts[1], parts[2], server, "--yes")
	if code != 0 || stdout != "the launch code\n" {
		t.Fatalf("receive: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if code := exitOf(t, sender); code != 0 || !strings.Contains(sender.stderr(), "Sent.") {
		t.Errorf("share: exit %d, stderr %q", code, sender.stderr())
	}
}

// A code can bring the link of a secret that is gone by now. receive says so
// as it does for a link, with the same exit code.
func TestReceivingAGoneSecretSaysItIsGone(t *testing.T) {
	srv := fakeServer(t)
	server := "--server=" + srv.URL
	sender, transferCode, link := shareWithCode(t, "secret\n", server)
	if _, stderr, code := runCLI(t, "", "receive", link, "--yes"); code != 0 {
		t.Fatalf("receive the link: exit %d, stderr %q", code, stderr)
	}

	stdout, stderr, code := runCLI(t, "", "receive", transferCode, server, "--yes")
	if code != ExitGone || stdout != "" || stderr != "secretli: this secret is gone: it may have expired, been opened or been deleted\n" {
		t.Errorf("receive: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if code := exitOf(t, sender); code != 0 {
		t.Errorf("share: exit %d, stderr %q", code, sender.stderr())
	}
}

func TestAWrongCodeFailsOnBothSides(t *testing.T) {
	srv := fakeServer(t)
	server := "--server=" + srv.URL
	sender, transferCode, link := shareWithCode(t, "secret\n", server)
	nameplate, _, _ := strings.Cut(transferCode, "-")
	wrong := nameplate + "-yoyo-zucchini"
	if transferCode == wrong {
		wrong = nameplate + "-acid-rocket"
	}

	_, stderr, code := runCLI(t, "", "receive", wrong, server, "--yes")
	if code != ExitPassword || !strings.Contains(stderr, "the code didn't match; ask for a new code") {
		t.Errorf("receive: exit %d, stderr %q", code, stderr)
	}
	if code := exitOf(t, sender); code != ExitPassword || !strings.Contains(sender.stderr(), "the code didn't match; share it again with --code") {
		t.Errorf("share: exit %d, stderr %q", code, sender.stderr())
	}
	// The secret is still there: nothing was delivered or opened.
	if stdout, _, code := runCLI(t, "", "receive", link, "--yes"); code != 0 || stdout != "secret\n" {
		t.Errorf("receive after the mismatch: exit %d, stdout %q", code, stdout)
	}
}

func TestShareWithACodeInJSON(t *testing.T) {
	srv := fakeServer(t)
	server := "--server=" + srv.URL

	sender := startCLI(t, "for your eyes\n", "share", "--code", "--json", server)
	var announced struct {
		Code          string    `json:"code"`
		CodeExpiresAt time.Time `json:"code_expires_at"`
		Link          string    `json:"link"`
		OwnerLink     string    `json:"owner_link"`
		Opens         string    `json:"opens"`
	}
	if err := json.Unmarshal([]byte(firstLine(t, sender)), &announced); err != nil {
		t.Fatal(err)
	}
	if announced.Code == "" || announced.OwnerLink != announced.Link+"!"+strings.SplitN(announced.OwnerLink, "!", 2)[1] || announced.Opens != "once" || announced.CodeExpiresAt.IsZero() {
		t.Errorf("announced %+v", announced)
	}

	stdout, stderr, code := runCLI(t, "", "receive", announced.Code, "--link", "--json", server)
	var received struct {
		Link string `json:"link"`
	}
	if code != 0 || json.Unmarshal([]byte(stdout), &received) != nil || received.Link != announced.Link {
		t.Fatalf("receive: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if code := exitOf(t, sender); code != 0 || !strings.HasSuffix(sender.stdout(), "{\"delivered\":true}\n") {
		t.Errorf("share: exit %d, stdout %q", code, sender.stdout())
	}
}

func TestReceiveRefusesBadCodes(t *testing.T) {
	srv := fakeServer(t)
	server := "--server=" + srv.URL
	for _, c := range []struct {
		args []string
		exit int
		says string
	}{
		{[]string{"receive", "7-acid-rocket", server, "--yes"}, ExitGone, "no transfer with that number"},
		{[]string{"receive", "acid-rocket", server, "--yes"}, ExitError, "or a code like 7-acid-rocket"},
		{[]string{"receive", srv.URL + "/s#" + strings.Repeat("A", 43), "--link"}, ExitError, "this is a link already"},
		{[]string{"receive", "7-acid-rokcet", server, "--yes"}, ExitError, `"rokcet" isn't a code word`},
		{[]string{"share", "-t", "x", "--code", "--qr", server}, ExitError, "leave out --qr"},
	} {
		_, stderr, code := runCLI(t, "", c.args...)
		if code != c.exit || !strings.Contains(stderr, c.says) {
			t.Errorf("%v: exit %d, stderr %q", c.args, code, stderr)
		}
	}
	// The code can come from stdin too.
	if _, stderr, code := runCLI(t, "7 acid rocket\n", "receive", server, "--yes"); code != ExitGone {
		t.Errorf("code from stdin: exit %d, stderr %q", code, stderr)
	}
}
