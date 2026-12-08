package share_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/secretli/cli/internal/share"
	"github.com/secretli/cli/internal/share/api"
	"github.com/secretli/format/go/transfer"
)

// This secretli speaks version 2 of the hand-over and nothing else. The
// tests here are about where it meets something that does not: a client
// that still speaks version 1, and a relay that answers as none of today's
// does. What the relay does with a version 1 transfer is the server's to
// test; these hold whether the relay still carries one or not.

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// request sends the relay a request of the test's own making, as a client
// from before versions does, and returns the status and the answer's
// members.
func request(t *testing.T, method, url, token string, body any) (int, map[string]any) {
	t.Helper()
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		payload = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, url, payload)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	if data, _ := io.ReadAll(resp.Body); len(data) > 0 {
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("%s %s answered %q: %v", method, url, data, err)
		}
	}
	return resp.StatusCode, out
}

// reason is the reason a refusal names in its details, or "".
func reason(answer map[string]any) string {
	details, _ := answer["details"].(map[string]any)
	reason, _ := details["reason"].(string)
	return reason
}

// A receiver that is behind is told to update, and the code it could not
// use still works for one that is not.
func TestAnOlderReceiverIsToldToUpdateAndTheCodeStillWorks(t *testing.T) {
	srv := newRelayServer(t)
	code, sent := sendInBackground(context.Background(), t, srv, transferLink)

	for what, claim := range map[string]map[string]any{
		"a claim that names no version": {"nameplate": code.Nameplate},
		"a claim that names version 1":  {"nameplate": code.Nameplate, "version": 1},
	} {
		status, refused := request(t, http.MethodPost, srv.URL+"/api/v1/transfers/claim", "", claim)
		if status != http.StatusBadRequest || reason(refused) != api.ReasonClientTooOld {
			t.Errorf("%s: status %d, %v; want a 400 with the reason %s", what, status, refused, api.ReasonClientTooOld)
		}
	}

	link, err := share.ReceiveWithCode(context.Background(), clientFor(srv), code)
	if err != nil || link != transferLink {
		t.Fatalf("receive after the refused claims = %q, %v", link, err)
	}
	if err := <-sent; err != nil {
		t.Errorf("send: %v", err)
	}
}

// The relay refuses a version 2 offer without its encapsulation key, and a
// version nobody speaks, plainly: neither is a matter of updating.
func TestTheRelayTakesAnEncapsulationKeyExactlyInVersion2(t *testing.T) {
	srv := newRelayServer(t)
	key := b64(randomBytes(t, transfer.EncapsulationKeySize))
	for what, extra := range map[string]map[string]any{
		"version 2 without a key":        {"version": 2},
		"version 2 with a key too short": {"version": 2, "ek": b64(randomBytes(t, transfer.EncapsulationKeySize-1))},
		"version 2 with a ciphertext":    {"version": 2, "ek": b64(randomBytes(t, transfer.KEMCiphertextSize))},
		"version 3":                      {"version": 3, "ek": key},
		"a version that is not a number": {"version": "2", "ek": key},
	} {
		offer := map[string]any{"transfer_id": b64(randomBytes(t, transfer.SIDSize)), "offer": b64(randomBytes(t, 32))}
		for k, v := range extra {
			offer[k] = v
		}
		if status, answer := request(t, http.MethodPost, srv.URL+"/api/v1/transfers", "", offer); status != http.StatusBadRequest || reason(answer) != "" {
			t.Errorf("%s: status %d, %v; want a plain 400", what, status, answer)
		}
	}
	// A version nobody speaks is refused for what it is, with no word on
	// who should update, whatever the nameplate holds.
	status, answer := request(t, http.MethodPost, srv.URL+"/api/v1/transfers/claim", "", map[string]any{"nameplate": 1, "version": 3})
	if status != http.StatusBadRequest || reason(answer) != "" {
		t.Errorf("a claim that names version 3: status %d, %v; want a plain 400", status, answer)
	}
}

// A version 2 answer has its ciphertext, and a refused answer is not the
// one answer a transfer takes.
func TestTheRelayTakesACiphertextExactlyInVersion2(t *testing.T) {
	srv := newRelayServer(t)
	c := clientFor(srv)
	answerTo := func(id, token string, answer map[string]any) int {
		status, _ := request(t, http.MethodPost, srv.URL+"/api/v1/transfers/"+id+"/answer", token, answer)
		return status
	}
	answer := func(ciphertext []byte) map[string]any {
		body := map[string]any{"share": b64(randomBytes(t, 32)), "confirmation": b64(randomBytes(t, transfer.ConfirmationSize))}
		if ciphertext != nil {
			body["ct"] = b64(ciphertext)
		}
		return body
	}

	id := b64(randomBytes(t, transfer.SIDSize))
	opened, err := c.OpenTransfer(context.Background(), id, randomBytes(t, 32), randomBytes(t, transfer.EncapsulationKeySize))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.CloseTransfer(context.Background(), id, opened.SenderToken, "cancelled") })
	claimed, err := c.ClaimTransfer(context.Background(), opened.Nameplate)
	if err != nil {
		t.Fatal(err)
	}
	for what, ciphertext := range map[string][]byte{
		"no ciphertext":                nil,
		"a ciphertext one byte short":  randomBytes(t, transfer.KEMCiphertextSize-1),
		"a key where a ciphertext was": randomBytes(t, transfer.EncapsulationKeySize),
	} {
		if status := answerTo(id, claimed.ReceiverToken, answer(ciphertext)); status != http.StatusBadRequest {
			t.Errorf("version 2 answer with %s: status %d, want 400", what, status)
		}
	}
	whole := answer(randomBytes(t, transfer.KEMCiphertextSize))
	if status := answerTo(id, claimed.ReceiverToken, whole); status != http.StatusNoContent {
		t.Fatalf("the whole answer after the refused ones: status %d", status)
	}
	// It is written once, the ciphertext included.
	if status := answerTo(id, claimed.ReceiverToken, whole); status != http.StatusNoContent {
		t.Errorf("the same answer again: status %d, want 204", status)
	}
	otherCiphertext := maps.Clone(whole)
	otherCiphertext["ct"] = b64(randomBytes(t, transfer.KEMCiphertextSize))
	if status := answerTo(id, claimed.ReceiverToken, otherCiphertext); status != http.StatusConflict {
		t.Errorf("the same answer with another ciphertext: status %d, want 409", status)
	}
	got, err := c.AwaitTransferAnswer(context.Background(), id, opened.SenderToken)
	if err != nil || got == nil || b64(got.Ciphertext) != whole["ct"] || b64(got.Share) != whole["share"] || b64(got.Confirmation) != whole["confirmation"] {
		t.Errorf("the sender reads %+v, %v; want the answer as it was posted", got, err)
	}

}

// canned is what a stub relay answers a route with.
type canned struct {
	status int
	body   string
}

// stubRelay is a relay that answers as it is told, for what the real one
// never does: a relay from before version 2, one that has moved on to a
// later one, an answer that lost a part on the way. Routes it was told
// nothing about answer 204. It notes what it was asked.
type stubRelay struct {
	*httptest.Server
	mu    sync.Mutex
	asked []string
}

func newStubRelay(t *testing.T, answers map[string]canned) *stubRelay {
	t.Helper()
	stub := &stubRelay{}
	mux := http.NewServeMux()
	for _, route := range []string{
		"POST /api/v1/transfers",
		"POST /api/v1/transfers/claim",
		"POST /api/v1/transfers/{id}/answer",
		"GET /api/v1/transfers/{id}/answer",
		"POST /api/v1/transfers/{id}/delivery",
		"GET /api/v1/transfers/{id}/delivery",
		"DELETE /api/v1/transfers/{id}",
	} {
		mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			stub.mu.Lock()
			stub.asked = append(stub.asked, r.Method+" "+r.URL.RequestURI())
			stub.mu.Unlock()
			answer, told := answers[route]
			if !told {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(answer.status)
			_, _ = io.WriteString(w, answer.body)
		})
	}
	stub.Server = httptest.NewServer(mux)
	t.Cleanup(stub.Close)
	return stub
}

func (s *stubRelay) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.asked)
}

// claimAnswer is a relay's answer to a claim, with the members given on top
// of the ones every version has. The share in it is a real one, so that
// nothing but what a test changes can be refused.
func claimAnswer(t *testing.T, id string, extra string) canned {
	t.Helper()
	offer, err := transfer.NewOffer(transfer.Party{Words: [2]string{"acid", "rocket"}, SID: randomBytes(t, transfer.SIDSize), Origin: "http://localhost"})
	if err != nil {
		t.Fatal(err)
	}
	return canned{http.StatusOK, fmt.Sprintf(`{"transfer_id":%q,"receiver_token":%q,"offer":%q,"expires_at":%q%s}`,
		id, b64(randomBytes(t, 32)), b64(offer.Share), time.Now().Add(10*time.Minute).UTC().Format(time.RFC3339), extra)}
}

// An offer that has an encapsulation key and that the relay does not name
// as one of version 2 is not run: the receiver stops, answers nothing and
// lets the sender go.
func TestAnOfferTheRelayDoesNotNameAsVersion2IsNotRun(t *testing.T) {
	key := fmt.Sprintf(`,"ek":%q`, b64(randomBytes(t, transfer.EncapsulationKeySize)))
	for what, extra := range map[string]string{
		"an encapsulation key without a version": key,
		"version 1 with an encapsulation key":    `,"version":1` + key,
		"version 3 with an encapsulation key":    `,"version":3` + key,
		"a version that is no number":            `,"version":null` + key,
	} {
		id := b64(randomBytes(t, transfer.SIDSize))
		stub := newStubRelay(t, map[string]canned{"POST /api/v1/transfers/claim": claimAnswer(t, id, extra)})

		_, err := share.ReceiveWithCode(context.Background(), api.New(stub.URL), transfer.Code{Nameplate: 7, Words: [2]string{"acid", "rocket"}})

		if !errors.Is(err, share.ErrBadTransfer) {
			t.Errorf("%s: receive = %v, want ErrBadTransfer", what, err)
		}
		want := []string{"POST /api/v1/transfers/claim", "DELETE /api/v1/transfers/" + id + "?reason=cancelled"}
		if got := stub.requests(); !slices.Equal(got, want) {
			t.Errorf("%s: the relay was asked %q, want %q", what, got, want)
		}
	}
}

// A claim the relay grants with an answer that does not decode is claimed
// all the same: the receiver stops and lets the sender go at once, rather
// than leave it waiting until the transfer expires.
func TestABrokenClaimAnswerReleasesTheTransfer(t *testing.T) {
	id := b64(randomBytes(t, transfer.SIDSize))
	key := fmt.Sprintf(`,"version":2,"ek":%q`, b64(randomBytes(t, transfer.EncapsulationKeySize)))
	expires := time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)
	token := b64(randomBytes(t, 32))
	for what, body := range map[string]string{
		"an offer that is no base64url": fmt.Sprintf(`{"transfer_id":%q,"receiver_token":%q,"offer":"not base64!","expires_at":%q%s}`, id, token, expires, key),
		"a key that is no base64url": fmt.Sprintf(`{"transfer_id":%q,"receiver_token":%q,"offer":%q,"expires_at":%q,"version":2,"ek":"not base64!"}`,
			id, token, b64(randomBytes(t, 32)), expires),
		"an expiry that is no time": fmt.Sprintf(`{"transfer_id":%q,"receiver_token":%q,"offer":%q,"expires_at":"soon"%s}`, id, token, b64(randomBytes(t, 32)), key),
	} {
		stub := newStubRelay(t, map[string]canned{"POST /api/v1/transfers/claim": {http.StatusOK, body}})

		_, err := share.ReceiveWithCode(context.Background(), api.New(stub.URL), transfer.Code{Nameplate: 7, Words: [2]string{"acid", "rocket"}})

		if !errors.Is(err, share.ErrBadTransfer) {
			t.Errorf("%s: receive = %v, want ErrBadTransfer", what, err)
		}
		want := []string{"POST /api/v1/transfers/claim", "DELETE /api/v1/transfers/" + id + "?reason=cancelled"}
		if got := stub.requests(); !slices.Equal(got, want) {
			t.Errorf("%s: the relay was asked %q, want %q", what, got, want)
		}
	}
}

// There is no way back to version 1: an offer without an encapsulation key,
// as a version 1 sender's is, and one whose key fails its check are a
// mismatch, as section 11.3 has it, and nothing is answered.
func TestAnOfferWithoutAGoodEncapsulationKeyIsAMismatch(t *testing.T) {
	version2 := func(key []byte) string { return fmt.Sprintf(`,"version":2,"ek":%q`, b64(key)) }
	for what, extra := range map[string]string{
		"an offer as a relay from before version 2 hands it out": ``,
		"version 1 without a key":                                `,"version":1`,
		"version 2 without a key":                                `,"version":2`,
		"version 2 with an empty key":                            `,"version":2,"ek":""`,
		"version 3 without a key":                                `,"version":3`,
		// Every coefficient is 4095, above the modulus.
		"a key that fails its check": version2(bytes.Repeat([]byte{0xff}, transfer.EncapsulationKeySize)),
		"a key one byte short":       version2(randomBytes(t, transfer.EncapsulationKeySize-1)),
		"a key one byte long":        version2(randomBytes(t, transfer.EncapsulationKeySize+1)),
		"a share where the key goes": version2(randomBytes(t, 32)),
	} {
		id := b64(randomBytes(t, transfer.SIDSize))
		stub := newStubRelay(t, map[string]canned{"POST /api/v1/transfers/claim": claimAnswer(t, id, extra)})

		_, err := share.ReceiveWithCode(context.Background(), api.New(stub.URL), transfer.Code{Nameplate: 7, Words: [2]string{"acid", "rocket"}})

		if !errors.Is(err, transfer.ErrCodeMismatch) {
			t.Errorf("%s: receive = %v, want ErrCodeMismatch", what, err)
		}
		want := []string{"POST /api/v1/transfers/claim", "DELETE /api/v1/transfers/" + id + "?reason=mismatch"}
		if got := stub.requests(); !slices.Equal(got, want) {
			t.Errorf("%s: the relay was asked %q, want %q", what, got, want)
		}
	}
}

// An answer that comes without a ciphertext, as a relay from before version
// 2 would pass one on, is a mismatch to the sender: nothing is delivered.
func TestAnAnswerWithoutItsCiphertextIsAMismatch(t *testing.T) {
	share32 := func() string {
		offer, err := transfer.NewOffer(transfer.Party{Words: [2]string{"acid", "rocket"}, SID: randomBytes(t, transfer.SIDSize), Origin: "http://localhost"})
		if err != nil {
			t.Fatal(err)
		}
		return b64(offer.Share)
	}
	for what, ciphertext := range map[string]string{
		"no ciphertext":               ``,
		"an empty ciphertext":         `,"ct":""`,
		"a ciphertext one byte short": fmt.Sprintf(`,"ct":%q`, b64(randomBytes(t, transfer.KEMCiphertextSize-1))),
	} {
		stub := newStubRelay(t, map[string]canned{
			"POST /api/v1/transfers": {http.StatusCreated, fmt.Sprintf(`{"nameplate":7,"sender_token":%q,"expires_at":%q}`,
				b64(randomBytes(t, 32)), time.Now().Add(10*time.Minute).UTC().Format(time.RFC3339))},
			"GET /api/v1/transfers/{id}/answer": {http.StatusOK, fmt.Sprintf(`{"share":%q,"confirmation":%q%s}`,
				share32(), b64(randomBytes(t, transfer.ConfirmationSize)), ciphertext)},
		})

		err := share.SendWithCode(context.Background(), api.New(stub.URL), transferLink, func(transfer.Code, time.Time) {})

		if !errors.Is(err, transfer.ErrCodeMismatch) {
			t.Errorf("%s: send = %v, want ErrCodeMismatch", what, err)
		}
		asked := stub.requests()
		if len(asked) != 3 || asked[0] != "POST /api/v1/transfers" || !strings.HasSuffix(asked[1], "/answer") ||
			!strings.HasPrefix(asked[2], "DELETE ") || !strings.HasSuffix(asked[2], "?reason=mismatch") {
			t.Errorf("%s: the relay was asked %q, want the transfer opened, the answer read and the transfer closed as a mismatch", what, asked)
		}
	}
}

// A relay that has moved on to a later version says so the way today's
// tells an older client: a 400 whose details name the reason. That, and
// not the words or the status alone, is what says to update.
func TestOnlyTheRelaysReasonSaysWhoIsBehind(t *testing.T) {
	refusal := func(status int, reason string) canned {
		details := ""
		if reason != "" {
			details = fmt.Sprintf(`,"details":{"reason":%q}`, reason)
		}
		return canned{status, `{"error":"this version of secretli is too old to hand over links with a code: update it, then try again"` + details + `}`}
	}
	send := func(answer canned) (announced bool, err error) {
		stub := newStubRelay(t, map[string]canned{"POST /api/v1/transfers": answer})
		err = share.SendWithCode(context.Background(), api.New(stub.URL), transferLink, func(transfer.Code, time.Time) { announced = true })
		return announced, err
	}
	receive := func(answer canned) error {
		stub := newStubRelay(t, map[string]canned{"POST /api/v1/transfers/claim": answer})
		_, err := share.ReceiveWithCode(context.Background(), api.New(stub.URL), transfer.Code{Nameplate: 7, Words: [2]string{"acid", "rocket"}})
		if asked := stub.requests(); len(asked) != 1 {
			t.Errorf("after a refused claim the relay was asked %q, want the claim alone", asked)
		}
		return err
	}

	if announced, err := send(refusal(http.StatusBadRequest, api.ReasonClientTooOld)); !errors.Is(err, share.ErrTooOld) || announced {
		t.Errorf("send to a relay that has moved on = %v, code announced: %t; want ErrTooOld and no code", err, announced)
	}
	if err := receive(refusal(http.StatusBadRequest, api.ReasonClientTooOld)); !errors.Is(err, share.ErrTooOld) {
		t.Errorf("receive from a relay that has moved on = %v, want ErrTooOld", err)
	}
	if err := receive(refusal(http.StatusBadRequest, api.ReasonPeerTooOld)); !errors.Is(err, share.ErrPeerTooOld) {
		t.Errorf("receive of an older sender's transfer = %v, want ErrPeerTooOld", err)
	}
	// A sender has no other device yet that could be the one behind.
	if announced, err := send(refusal(http.StatusBadRequest, api.ReasonPeerTooOld)); errors.Is(err, share.ErrPeerTooOld) || !api.IsStatus(err, http.StatusBadRequest) || announced {
		t.Errorf("send, told that the other device is behind = %v, code announced: %t; want the relay's answer as it is and no code", err, announced)
	}

	// The same words without the reason, an unknown reason, and the reason
	// under another status are what they always were.
	plain := func(err error) bool {
		return err != nil && !errors.Is(err, share.ErrTooOld) && !errors.Is(err, share.ErrPeerTooOld)
	}
	for what, answer := range map[string]canned{
		"a 400 without a reason":      refusal(http.StatusBadRequest, ""),
		"a 400 with another reason":   refusal(http.StatusBadRequest, "something_else"),
		"the reason under a 403":      refusal(http.StatusForbidden, api.ReasonClientTooOld),
		"the reason under a 422":      refusal(http.StatusUnprocessableEntity, api.ReasonPeerTooOld),
		"the reason as another type":  {http.StatusBadRequest, `{"error":"no","details":{"reason":2}}`},
		"details that are no members": {http.StatusBadRequest, `{"error":"no","details":"client_too_old"}`},
	} {
		if _, err := send(answer); !plain(err) || !api.IsStatus(err, answer.status) {
			t.Errorf("send, %s: %v; want the relay's answer as it is", what, err)
		}
		if err := receive(answer); !plain(err) || !api.IsStatus(err, answer.status) {
			t.Errorf("receive, %s: %v; want the relay's answer as it is", what, err)
		}
	}
}
