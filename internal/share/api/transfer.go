package api

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// TransferVersion is the version of the hand-over this client speaks
// (FORMAT.md section 11): CPace together with an ML-KEM-768 encapsulation.
// It tells the relay so when it opens a transfer and when it claims one,
// and the relay refuses both when this client is behind.
const TransferVersion = 2

// Why the relay refuses to open or to hand out a transfer over its version:
// the reason in the details of a 400.
const (
	// ReasonClientTooOld: this client is the side that has to update.
	ReasonClientTooOld = "client_too_old"
	// ReasonPeerTooOld: the sender of the transfer is. The relay of today
	// carries one version and never says so; one that carries two while
	// the hand-over moves to the next does.
	ReasonPeerTooOld = "peer_too_old"
)

// OpenedTransfer is a short-code transfer the sender opened: the nameplate
// that goes into the code, and the sender's token for its legs.
type OpenedTransfer struct {
	Nameplate   int
	SenderToken string
	ExpiresAt   time.Time
}

// ClaimedTransfer is a transfer the receiver joined by its nameplate: its id,
// which is the session id, the receiver's token and the sender's offer, its
// share and its encapsulation key.
type ClaimedTransfer struct {
	TransferID    string
	ReceiverToken string
	// Version is the transfer's as the relay states it, and 0 when it
	// states none, which no relay of today does.
	Version int
	Offer   []byte
	// EncapsulationKey is empty when the relay sent none.
	EncapsulationKey []byte
	ExpiresAt        time.Time
}

// BrokenClaimError is a claim the relay granted with an answer that does not
// decode. The transfer is claimed nonetheless, so it carries what closing it
// takes.
type BrokenClaimError struct {
	TransferID    string
	ReceiverToken string
	Err           error
}

func (e *BrokenClaimError) Error() string { return e.Err.Error() }

func (e *BrokenClaimError) Unwrap() error { return e.Err }

// TransferAnswer is the receiver's leg: its share, its ML-KEM ciphertext
// and its confirmation tag.
type TransferAnswer struct {
	Share []byte
	// Ciphertext is empty when the relay sent none.
	Ciphertext   []byte
	Confirmation []byte
}

// OpenTransfer opens a transfer with the sender's offer, its share and its
// encapsulation key. The sender picks the id, because its offer depends on
// it.
func (c *Client) OpenTransfer(ctx context.Context, transferID string, offer, encapsulationKey []byte) (*OpenedTransfer, error) {
	var body struct {
		Nameplate   int    `json:"nameplate"`
		SenderToken string `json:"sender_token"`
		ExpiresAt   string `json:"expires_at"`
	}
	payload, err := json.Marshal(struct {
		TransferID string `json:"transfer_id"`
		Offer      string `json:"offer"`
		Version    int    `json:"version"`
		EK         string `json:"ek"`
	}{transferID, encodeValue(offer), TransferVersion, encodeValue(encapsulationKey)})
	if err != nil {
		return nil, fmt.Errorf("encode transfer: %w", err)
	}
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/transfers", jsonHeaders(""), payload, &body); err != nil {
		return nil, err
	}
	expires, err := time.Parse(time.RFC3339, body.ExpiresAt)
	if err != nil {
		return nil, fmt.Errorf("transfer expires_at: %w", err)
	}
	return &OpenedTransfer{Nameplate: body.Nameplate, SenderToken: body.SenderToken, ExpiresAt: expires}, nil
}

// ClaimTransfer joins the transfer under a nameplate. A nameplate can be
// claimed once: 404 means there is no such transfer, 409 that it was taken.
// A claim the relay refuses over the version is a 400 whose details name the
// reason, ReasonClientTooOld or ReasonPeerTooOld, and takes nothing. An
// answer whose values do not decode is a *BrokenClaimError: the transfer is
// claimed all the same, and the caller has to let it go.
func (c *Client) ClaimTransfer(ctx context.Context, nameplate int) (*ClaimedTransfer, error) {
	var body struct {
		TransferID    string `json:"transfer_id"`
		ReceiverToken string `json:"receiver_token"`
		Version       int    `json:"version"`
		Offer         string `json:"offer"`
		EK            string `json:"ek"`
		ExpiresAt     string `json:"expires_at"`
	}
	payload, err := json.Marshal(map[string]int{"nameplate": nameplate, "version": TransferVersion})
	if err != nil {
		return nil, fmt.Errorf("encode claim: %w", err)
	}
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/transfers/claim", jsonHeaders(""), payload, &body); err != nil {
		return nil, err
	}
	broken := func(what string, err error) error {
		return &BrokenClaimError{TransferID: body.TransferID, ReceiverToken: body.ReceiverToken, Err: fmt.Errorf("%s: %w", what, err)}
	}
	offer, err := DecodeValue(body.Offer)
	if err != nil {
		return nil, broken("transfer offer", err)
	}
	encapsulationKey, err := DecodeValue(body.EK)
	if err != nil {
		return nil, broken("transfer encapsulation key", err)
	}
	expires, err := time.Parse(time.RFC3339, body.ExpiresAt)
	if err != nil {
		return nil, broken("transfer expires_at", err)
	}
	return &ClaimedTransfer{
		TransferID: body.TransferID, ReceiverToken: body.ReceiverToken, Version: body.Version,
		Offer: offer, EncapsulationKey: encapsulationKey, ExpiresAt: expires,
	}, nil
}

// PostTransferAnswer stores the receiver's answer. Repeating it is safe.
func (c *Client) PostTransferAnswer(ctx context.Context, transferID, token string, answer TransferAnswer) error {
	payload, err := json.Marshal(map[string]string{
		"share": encodeValue(answer.Share), "ct": encodeValue(answer.Ciphertext), "confirmation": encodeValue(answer.Confirmation),
	})
	if err != nil {
		return fmt.Errorf("encode answer: %w", err)
	}
	return c.doJSON(ctx, http.MethodPost, transferPath(transferID, "/answer"), jsonHeaders(token), payload, nil)
}

// AwaitTransferAnswer waits up to the server's long-poll window for the
// answer, and returns nil when the window passed without one.
func (c *Client) AwaitTransferAnswer(ctx context.Context, transferID, token string) (*TransferAnswer, error) {
	var body struct {
		Share        string `json:"share"`
		CT           string `json:"ct"`
		Confirmation string `json:"confirmation"`
	}
	ok, err := c.longPoll(ctx, transferPath(transferID, "/answer"), token, &body)
	if err != nil || !ok {
		return nil, err
	}
	share, err := DecodeValue(body.Share)
	if err != nil {
		return nil, fmt.Errorf("answer share: %w", err)
	}
	ciphertext, err := DecodeValue(body.CT)
	if err != nil {
		return nil, fmt.Errorf("answer ciphertext: %w", err)
	}
	confirmation, err := DecodeValue(body.Confirmation)
	if err != nil {
		return nil, fmt.Errorf("answer confirmation: %w", err)
	}
	return &TransferAnswer{Share: share, Ciphertext: ciphertext, Confirmation: confirmation}, nil
}

// PostTransferDelivery stores the sealed link, which ends the transfer.
// Repeating it is safe.
func (c *Client) PostTransferDelivery(ctx context.Context, transferID, token string, sealed []byte) error {
	payload, err := json.Marshal(map[string]string{"sealed": encodeValue(sealed)})
	if err != nil {
		return fmt.Errorf("encode delivery: %w", err)
	}
	return c.doJSON(ctx, http.MethodPost, transferPath(transferID, "/delivery"), jsonHeaders(token), payload, nil)
}

// AwaitTransferDelivery waits up to the server's long-poll window for the
// sealed link, and returns nil when the window passed without it.
func (c *Client) AwaitTransferDelivery(ctx context.Context, transferID, token string) ([]byte, error) {
	var body struct {
		Sealed string `json:"sealed"`
	}
	ok, err := c.longPoll(ctx, transferPath(transferID, "/delivery"), token, &body)
	if err != nil || !ok {
		return nil, err
	}
	sealed, err := DecodeValue(body.Sealed)
	if err != nil {
		return nil, fmt.Errorf("sealed link: %w", err)
	}
	return sealed, nil
}

// CloseTransfer ends a transfer early, with the reason cancelled or mismatch.
func (c *Client) CloseTransfer(ctx context.Context, transferID, token, reason string) error {
	path := transferPath(transferID, "") + "?reason=" + url.QueryEscape(reason)
	return c.doJSON(ctx, http.MethodDelete, path, jsonHeaders(token), nil, nil)
}

// longPoll is one GET that the server holds until the leg exists or its
// window passes; 204 is the window passing, and ok is false then.
func (c *Client) longPoll(ctx context.Context, path, token string, out any) (bool, error) {
	resp, err := c.do(ctx, brief, http.MethodGet, path, jsonHeaders(token), nil, 0, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, resp.Body)
		return false, nil
	}
	if err := json.UnmarshalRead(resp.Body, out); err != nil {
		return false, &Error{Status: resp.StatusCode, Message: "unreadable answer: " + err.Error(), RequestID: resp.Header.Get(headerRequestID)}
	}
	return true, nil
}

func transferPath(transferID, leg string) string {
	return "/api/v1/transfers/" + url.PathEscape(transferID) + leg
}

func jsonHeaders(token string) http.Header {
	h := http.Header{"Content-Type": {"application/json"}}
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	return h
}

func encodeValue(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeValue reads bytes the server sends as text: canonical unpadded
// base64url only, as the format's readers accept it (FORMAT.md section 1).
// encoding/base64 skips line breaks even in strict mode, so the alphabet is
// checked first; Strict refuses bits set past the last byte.
func DecodeValue(s string) ([]byte, error) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return nil, errors.New("not base64url")
		}
	}
	return base64.RawURLEncoding.Strict().DecodeString(s)
}
