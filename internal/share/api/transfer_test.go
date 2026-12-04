package api_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	"github.com/secretli/cli/internal/share/api"
)

// The client speaks version 2 of the hand-over: it says so when it opens a
// transfer and when it claims one, sends its encapsulation key with the
// offer and its ciphertext with the answer, and reads both back.
func TestTransferRequestsSpeakVersion2(t *testing.T) {
	var mu sync.Mutex
	sent := map[string]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := r.Method + " " + r.URL.Path
		var body map[string]any
		if data, _ := io.ReadAll(r.Body); len(data) > 0 {
			if err := json.Unmarshal(data, &body); err != nil {
				t.Errorf("%s sent %q: %v", route, data, err)
			}
		}
		mu.Lock()
		sent[route] = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch route {
		case "POST /api/v1/transfers":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"nameplate":7,"sender_token":"s","expires_at":"2026-12-04T12:00:00Z"}`)
		case "POST /api/v1/transfers/claim":
			_, _ = io.WriteString(w, `{"transfer_id":"id","receiver_token":"r","version":2,"offer":"AAEC","ek":"AwQF","expires_at":"2026-12-04T12:00:00Z"}`)
		case "GET /api/v1/transfers/id/answer":
			_, _ = io.WriteString(w, `{"share":"AAEC","ct":"AwQF","confirmation":"BgcI"}`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	c, ctx := api.New(srv.URL), context.Background()
	share, key, tag := []byte{0, 1, 2}, []byte{3, 4, 5}, []byte{6, 7, 8}

	if _, err := c.OpenTransfer(ctx, "id", share, key); err != nil {
		t.Fatal(err)
	}
	claimed, err := c.ClaimTransfer(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if claimed.Version != 2 || !bytes.Equal(claimed.Offer, share) || !bytes.Equal(claimed.EncapsulationKey, key) {
		t.Errorf("claimed version %d, offer %v, key %v", claimed.Version, claimed.Offer, claimed.EncapsulationKey)
	}
	if err := c.PostTransferAnswer(ctx, "id", "r", api.TransferAnswer{Share: share, Ciphertext: key, Confirmation: tag}); err != nil {
		t.Fatal(err)
	}
	answer, err := c.AwaitTransferAnswer(ctx, "id", "s")
	if err != nil || answer == nil {
		t.Fatalf("answer = %v, %v", answer, err)
	}
	if !bytes.Equal(answer.Share, share) || !bytes.Equal(answer.Ciphertext, key) || !bytes.Equal(answer.Confirmation, tag) {
		t.Errorf("answer = %+v", answer)
	}

	mu.Lock()
	defer mu.Unlock()
	for route, want := range map[string]map[string]any{
		"POST /api/v1/transfers":           {"transfer_id": "id", "offer": "AAEC", "version": float64(2), "ek": "AwQF"},
		"POST /api/v1/transfers/claim":     {"nameplate": float64(7), "version": float64(2)},
		"POST /api/v1/transfers/id/answer": {"share": "AAEC", "ct": "AwQF", "confirmation": "BgcI"},
	} {
		if !reflect.DeepEqual(sent[route], want) {
			t.Errorf("%s sent %v, want %v", route, sent[route], want)
		}
	}
}

// What a relay leaves out is read as nothing, for the caller to judge: no
// version, no encapsulation key, no ciphertext.
func TestTransferAnswersWithoutTheirVersion2PartsAreReadAsEmpty(t *testing.T) {
	claimed, err := answering(t, http.StatusOK, `{"transfer_id":"id","receiver_token":"r","offer":"AAEC","expires_at":"2026-12-04T12:00:00Z"}`).
		ClaimTransfer(context.Background(), 7)
	if err != nil || claimed.Version != 0 || len(claimed.EncapsulationKey) != 0 {
		t.Errorf("a claim answered as before version 2: %+v, %v; want no version and no key", claimed, err)
	}
	answer, err := answering(t, http.StatusOK, `{"share":"AAEC","confirmation":"BgcI"}`).AwaitTransferAnswer(context.Background(), "id", "s")
	if err != nil || answer == nil || len(answer.Ciphertext) != 0 {
		t.Errorf("an answer as before version 2: %+v, %v; want no ciphertext", answer, err)
	}
}

// The encapsulation key and the ciphertext are read in the canonical form
// only, like every value the relay sends as text.
func TestTransferKeyAndCiphertextMustBeCanonicalBase64URL(t *testing.T) {
	for what, read := range map[string]func(string) error{
		"encapsulation key": func(ek string) error {
			body := fmt.Sprintf(`{"transfer_id":"id","receiver_token":"t","version":2,"offer":"AAEC","ek":%q,"expires_at":"2026-12-04T12:00:00Z"}`, ek)
			_, err := answering(t, http.StatusOK, body).ClaimTransfer(context.Background(), 7)
			return err
		},
		"ciphertext": func(ct string) error {
			body := fmt.Sprintf(`{"share":"AAEC","ct":%q,"confirmation":"AAEC"}`, ct)
			_, err := answering(t, http.StatusOK, body).AwaitTransferAnswer(context.Background(), "id", "t")
			return err
		},
	} {
		if err := read("AAEC"); err != nil {
			t.Errorf("a canonical %s was refused: %v", what, err)
		}
		for _, value := range []string{"AAEC=", "AAE\nC", "AA+C", "AA/C", "AAEC ", "AAF", "AAEDAQ="} {
			if err := read(value); err == nil {
				t.Errorf("%s %q was accepted", what, value)
			}
		}
	}
}
