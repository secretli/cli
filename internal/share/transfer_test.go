package share_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/secretli/cli/internal/share"
	"github.com/secretli/cli/internal/share/api"
	"github.com/secretli/cli/internal/share/sharetest"
	"github.com/secretli/format/go/transfer"
)

const transferLink = "https://secretli.example/s#dHMtdmVjdG9ycy1zaGFyZS1zZWNyZXQtMDAwMDAwMDA"

func TestOriginIsSpelledLikeABrowser(t *testing.T) {
	for in, want := range map[string]string{
		"https://secretli.app":           "https://secretli.app",
		"HTTPS://SecretLI.app:443/":      "https://secretli.app",
		"https://secretli.app:8443/path": "https://secretli.app:8443",
		"http://localhost:8080":          "http://localhost:8080",
		"http://LOCALHOST:80":            "http://localhost",
		"http://[::1]:8080":              "http://[::1]:8080",
		"http://127.0.0.1:5173":          "http://127.0.0.1:5173",
		"https://[2001:DB8:0::1]:443":    "https://[2001:db8::1]",
		"https://192.0.2.1/":             "https://192.0.2.1",
	} {
		if got, err := share.Origin(in); err != nil || got != want {
			t.Errorf("Origin(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", "secretli.app", "ftp://secretli.app",
		// http only for this machine, as for links.
		"http://secretli.app", "http://192.168.1.2:8080", "http://[::ffff:127.0.0.1]",
		"https://[fe80::1%25en0]", "https://secretli.app:99999",
	} {
		if got, err := share.Origin(in); err == nil {
			t.Errorf("Origin(%q) = %q, want an error", in, got)
		}
	}
}

// sendInBackground starts SendWithCode and hands back the code once the
// transfer is open, and the send's result when it ends.
func sendInBackground(ctx context.Context, t *testing.T, srv *sharetest.Target, link string) (transfer.Code, <-chan error) {
	t.Helper()
	c := clientFor(srv)
	codes := make(chan transfer.Code, 1)
	done := make(chan error, 1)
	go func() {
		done <- share.SendWithCode(ctx, c, link, func(code transfer.Code, expiresAt time.Time) {
			if time.Until(expiresAt) < 5*time.Minute {
				t.Errorf("code expires at %v", expiresAt)
			}
			codes <- code
		})
	}()
	select {
	case code := <-codes:
		return code, done
	case err := <-done:
		t.Fatalf("send ended before the code was ready: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no code")
	}
	return transfer.Code{}, nil
}

func newRelayServer(t *testing.T) *sharetest.Target {
	t.Helper()
	_, srv := newClient(t, 32*1024*1024)
	return srv
}

func TestHandsALinkOverWithACode(t *testing.T) {
	srv := newRelayServer(t)
	code, sent := sendInBackground(context.Background(), t, srv, transferLink)
	if code.Nameplate < 1 || code.Nameplate > 999 {
		t.Errorf("nameplate = %d", code.Nameplate)
	}

	c := clientFor(srv)
	link, err := share.ReceiveWithCode(context.Background(), c, code)
	if err != nil {
		t.Fatal(err)
	}
	if link != transferLink {
		t.Errorf("received %q", link)
	}
	if err := <-sent; err != nil {
		t.Errorf("send: %v", err)
	}
	if fake := srv.Fake(); fake != nil {
		if states := fake.Transfers(); len(states) != 1 || states[0].Closed != "done" || !states[0].Delivered {
			t.Errorf("transfers = %+v", states)
		}
	}
}

func TestAWrongCodeDeliversNothing(t *testing.T) {
	srv := newRelayServer(t)
	code, sent := sendInBackground(context.Background(), t, srv, transferLink)

	wrong := code
	wrong.Words[1] = "yoyo"
	if code.Words[1] == "yoyo" {
		wrong.Words[1] = "zucchini"
	}
	c := clientFor(srv)
	_, err := share.ReceiveWithCode(context.Background(), c, wrong)

	if !errors.Is(err, transfer.ErrCodeMismatch) {
		t.Errorf("receive: %v", err)
	}
	if err := <-sent; !errors.Is(err, transfer.ErrCodeMismatch) {
		t.Errorf("send: %v", err)
	}
	if fake := srv.Fake(); fake != nil {
		if states := fake.Transfers(); len(states) != 1 || states[0].Closed != "mismatch" || states[0].Delivered {
			t.Errorf("transfers = %+v", states)
		}
	}
}

func TestANameplateIsClaimedOnce(t *testing.T) {
	srv := newRelayServer(t)
	c := clientFor(srv)

	if _, err := share.ReceiveWithCode(context.Background(), c, transfer.Code{Nameplate: 999, Words: [2]string{"acid", "rocket"}}); !errors.Is(err, share.ErrNoSuchTransfer) {
		t.Errorf("unknown nameplate: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	code, _ := sendInBackground(ctx, t, srv, transferLink)
	if _, err := c.ClaimTransfer(context.Background(), code.Nameplate); err != nil {
		t.Fatal(err)
	}
	if _, err := share.ReceiveWithCode(context.Background(), c, code); !errors.Is(err, share.ErrTransferClaimed) {
		t.Errorf("second claim: %v", err)
	}
}

func TestAnInterruptedSenderReleasesTheCode(t *testing.T) {
	srv := newRelayServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	code, sent := sendInBackground(ctx, t, srv, transferLink)

	cancel()

	if err := <-sent; !errors.Is(err, context.Canceled) {
		t.Errorf("send: %v", err)
	}
	if fake := srv.Fake(); fake != nil {
		if states := fake.Transfers(); len(states) != 1 || states[0].Closed != "cancelled" {
			t.Errorf("transfers = %+v", states)
		}
	}
	c := clientFor(srv)
	if _, err := share.ReceiveWithCode(context.Background(), c, code); !errors.Is(err, share.ErrNoSuchTransfer) {
		t.Errorf("receive after the sender stopped: %v", err)
	}
}

func TestTheReceiverHearsThatTheSenderStopped(t *testing.T) {
	srv := newRelayServer(t)
	c := clientFor(srv)
	// A sender that opens the transfer and stops once it was answered.
	party := transfer.Party{Words: [2]string{"acid", "rocket"}, Origin: mustOrigin(t, srv.URL)}
	party.SID, _ = transfer.NewSID()
	offer, err := transfer.NewOffer(party)
	if err != nil {
		t.Fatal(err)
	}
	id := base64.RawURLEncoding.EncodeToString(party.SID)
	opened, err := c.OpenTransfer(context.Background(), id, offer.Share, offer.EncapsulationKey)
	if err != nil {
		t.Fatal(err)
	}
	received := make(chan error, 1)
	go func() {
		_, err := share.ReceiveWithCode(context.Background(), c, transfer.Code{Nameplate: opened.Nameplate, Words: party.Words})
		received <- err
	}()
	// Wait the way the sender does: through the relay, until the answer is there.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for {
		answer, err := c.AwaitTransferAnswer(ctx, id, opened.SenderToken)
		if err != nil {
			t.Fatalf("never answered: %v", err)
		}
		if answer != nil {
			break
		}
	}
	if err := c.CloseTransfer(context.Background(), id, opened.SenderToken, "cancelled"); err != nil {
		t.Fatal(err)
	}

	ended, ok := errors.AsType[*transfer.EndedError](<-received)
	if !ok || ended.Reason != "cancelled" {
		t.Errorf("receive: %v", ended)
	}
}

func clientFor(srv *sharetest.Target) *api.Client { return api.New(srv.URL) }

func mustOrigin(t *testing.T, server string) string {
	t.Helper()
	origin, err := share.Origin(server)
	if err != nil {
		t.Fatal(err)
	}
	return origin
}

// The sender keeps its own deadline: a relay that says the transfer lives an
// hour and never answers does not keep it waiting past it. It then ends as
// an expired transfer, lets the transfer go, and the code was announced
// with the sender's deadline, not the relay's.
func TestASenderStopsAtItsOwnDeadline(t *testing.T) {
	defer share.SetSenderWait(300 * time.Millisecond)()
	stub := newStubRelay(t, map[string]canned{
		"POST /api/v1/transfers": {http.StatusCreated, fmt.Sprintf(`{"nameplate":7,"sender_token":%q,"expires_at":%q}`,
			b64(randomBytes(t, 32)), time.Now().Add(time.Hour).UTC().Format(time.RFC3339))},
	})

	started := time.Now()
	var announced time.Time
	err := share.SendWithCode(context.Background(), api.New(stub.URL), transferLink, func(_ transfer.Code, expiresAt time.Time) { announced = expiresAt })
	took := time.Since(started)

	if ended, ok := errors.AsType[*transfer.EndedError](err); !ok || ended.Reason != "expired" {
		t.Fatalf("send = %v, want an expired transfer", err)
	}
	if took > 5*time.Second {
		t.Errorf("send gave up after %s, want about its own deadline of 300ms", took)
	}
	if announced.After(started.Add(time.Second)) {
		t.Errorf("the code was announced as good until %s, want the sender's own deadline", announced.Format(time.RFC3339Nano))
	}
	asked := stub.requests()
	if last := asked[len(asked)-1]; !strings.HasPrefix(last, "DELETE ") || !strings.HasSuffix(last, "?reason=cancelled") {
		t.Errorf("the relay was asked last %q, want the transfer closed as cancelled", last)
	}
}
