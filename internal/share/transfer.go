package share

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/secretli/cli/internal/share/api"
	"github.com/secretli/format/go/link"
	"github.com/secretli/format/go/transfer"
)

// closeTimeout bounds the request that releases the other side after an
// interruption, when the command's own context is already done.
const closeTimeout = 5 * time.Second

var (
	// ErrNoSuchTransfer is a nameplate the relay has no open transfer under.
	ErrNoSuchTransfer = errors.New("no transfer with that number")
	// ErrTransferClaimed is a nameplate someone else claimed already.
	ErrTransferClaimed = errors.New("that code was already used")
	// ErrBadTransfer is a transfer the relay handed back mangled: its id, or
	// an offer with an encapsulation key that the relay does not name as one
	// of this secretli's version. Such a transfer is not run.
	ErrBadTransfer = errors.New("the relay answered with a broken transfer")
	// ErrTooOld is the relay refusing this secretli's version of the
	// hand-over: the relay speaks a newer one, or the code's sender does.
	ErrTooOld = errors.New("this secretli is too old to hand over links with a code")
	// ErrPeerTooOld is a code whose sender speaks an older version of the
	// hand-over. The transfer stays unclaimed.
	ErrPeerTooOld = errors.New("the other device runs an outdated secretli")
)

// Origin is a server's URL the way a browser writes its origin: scheme and
// host in lower case, an IPv6 address in its canonical form, the default
// port left out. It is part of what both sides of a transfer must agree on,
// so the CLI and the web app have to spell it the same. It takes what people
// type for --server, a path or a trailing slash included, and holds it to
// the rule for links (FORMAT.md section 3): http is only for this machine.
func Origin(server string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(server))
	// url.Parse lower-cases the scheme already.
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", fmt.Errorf("not a server address: %q", server)
	}
	// The link reader holds the one rule for origins: what it makes of a
	// link to this server is the server's origin.
	asLink := func(scheme string) (link.Link, error) {
		return link.Parse(scheme + "://" + u.Host + "/s#" + strings.Repeat("A", 43))
	}
	l, err := asLink(u.Scheme)
	if err != nil {
		if _, httpsErr := asLink("https"); u.Scheme == "http" && httpsErr == nil {
			return "", fmt.Errorf("%s: http is only for this machine (localhost); use https", server)
		}
		return "", fmt.Errorf("not a server address: %q", server)
	}
	return l.Origin, nil
}

// senderWait is how long a sender waits for the receiver, by its own clock
// from just before it opens the transfer: a transfer's ten minutes. The
// relay says when a transfer expires, but a relay that does not keep to it,
// or whoever answers in its place, could keep the sender waiting longer;
// with a break of the curve, every minute of that is time to search the
// codes (FORMAT.md section 11.4). So the sender stops at its own deadline,
// whatever the relay says. A variable, so that the tests can shorten it.
var senderWait = 10 * time.Minute

// SendWithCode opens a transfer for the link at the client's server and
// tells ready the code to show, then waits until the receiver typed the
// same code and hands the link over. A wrong code returns
// transfer.ErrCodeMismatch; a transfer that expired, by the relay's word or
// at the sender's own deadline, or that the other side stopped returns a
// *transfer.EndedError. Any other failure, an interruption included, ends
// the transfer so the other side stops waiting.
func SendWithCode(ctx context.Context, c *api.Client, link string, ready func(code transfer.Code, expiresAt time.Time)) error {
	if len(link) > transfer.MaxLinkSize {
		return transfer.ErrLinkTooLong
	}
	origin, err := Origin(c.BaseURL)
	if err != nil {
		return err
	}
	sid, err := transfer.NewSID()
	if err != nil {
		return err
	}
	words, err := transfer.RandomWords()
	if err != nil {
		return err
	}
	party := transfer.Party{Words: words, SID: sid, Origin: origin}
	offer, err := transfer.NewOffer(party)
	if err != nil {
		return err
	}
	transferID := base64.RawURLEncoding.EncodeToString(sid)
	deadline := time.Now().Add(senderWait)
	opened, err := c.OpenTransfer(ctx, transferID, offer.Share, offer.EncapsulationKey)
	if err != nil {
		// A relay that no longer carries this version says so here. No other
		// device is in the transfer yet that could be the one behind.
		if refusalReason(err) == api.ReasonClientTooOld {
			return ErrTooOld
		}
		return err
	}
	expiresAt := opened.ExpiresAt
	if deadline.Before(expiresAt) {
		expiresAt = deadline
	}
	ready(transfer.Code{Nameplate: opened.Nameplate, Words: words}, expiresAt)

	relay := senderRelay{relay{c: c, id: transferID, token: opened.SenderToken}}
	waiting, stop := context.WithDeadline(ctx, deadline)
	defer stop()
	err = transfer.Send(waiting, relay, party, offer, link)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		// The sender's own deadline, not an interruption: the code expired.
		relay.release(ctx)
		return &transfer.EndedError{Reason: "expired"}
	}
	if err != nil && !transferOver(err) {
		relay.release(ctx)
	}
	return err
}

// ReceiveWithCode claims the transfer behind a code and returns the link it
// carries. The errors are those of SendWithCode, ErrNoSuchTransfer or
// ErrTransferClaimed for a nameplate that cannot be claimed, ErrTooOld or
// ErrPeerTooOld when the relay refuses the claim over the version, which
// takes nothing, and ErrBadTransfer for a claim whose answer is broken. An
// offer that comes without the sender's encapsulation key, as one of
// version 1 did, is never run as an older one: it is a mismatch.
func ReceiveWithCode(ctx context.Context, c *api.Client, code transfer.Code) (string, error) {
	origin, err := Origin(c.BaseURL)
	if err != nil {
		return "", err
	}
	claimed, err := c.ClaimTransfer(ctx, code.Nameplate)
	switch {
	case api.IsStatus(err, http.StatusNotFound):
		return "", ErrNoSuchTransfer
	case api.IsStatus(err, http.StatusConflict):
		return "", ErrTransferClaimed
	case err != nil:
		// Claimed, but not with anything to run: let the sender go now
		// rather than at the expiry.
		if broken, ok := errors.AsType[*api.BrokenClaimError](err); ok {
			relay{c: c, id: broken.TransferID, token: broken.ReceiverToken}.release(ctx)
			return "", ErrBadTransfer
		}
		switch refusalReason(err) {
		case api.ReasonClientTooOld:
			return "", ErrTooOld
		case api.ReasonPeerTooOld:
			return "", ErrPeerTooOld
		}
		return "", err
	}
	relay := receiverRelay{relay{c: c, id: claimed.TransferID, token: claimed.ReceiverToken}}
	sid, err := api.DecodeValue(claimed.TransferID)
	if err != nil || len(sid) != transfer.SIDSize {
		relay.release(ctx)
		return "", ErrBadTransfer
	}
	// An offer with an encapsulation key has to be one the relay names as
	// this version's. One without a key, or with one that fails its check, is
	// the library's to refuse: a mismatch (FORMAT.md section 11.3), whatever
	// the relay says of it.
	if len(claimed.EncapsulationKey) != 0 && claimed.Version != api.TransferVersion {
		relay.release(ctx)
		return "", ErrBadTransfer
	}
	party := transfer.Party{Words: code.Words, SID: sid, Origin: origin}
	link, err := transfer.Receive(ctx, relay, party, claimed.Offer, claimed.EncapsulationKey)
	if err != nil && !transferOver(err) {
		relay.release(ctx)
	}
	return link, err
}

// refusalReason is the reason the relay gives for a refusal over a
// transfer's version, or "": it names the side that is behind in the
// details of a 400. Its words are for clients from before they knew of
// versions, and are not looked at.
func refusalReason(err error) string {
	var apiErr *api.Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
		return ""
	}
	reason, _ := apiErr.Details["reason"].(string)
	return reason
}

// transferOver reports whether the transfer has ended on the relay already:
// closed as a mismatch, or ended by the other side or by its expiry.
// Closing it again would only send a misleading "cancelled".
func transferOver(err error) bool {
	_, ended := errors.AsType[*transfer.EndedError](err)
	return ended || errors.Is(err, transfer.ErrCodeMismatch)
}

// relay is one side's view of a transfer at the server.
type relay struct {
	c     *api.Client
	id    string
	token string
}

func (r relay) Close(ctx context.Context, reason transfer.CloseReason) error {
	return ended(r.c.CloseTransfer(ctx, r.id, r.token, string(reason)))
}

// release closes the transfer as cancelled, even after an interruption,
// so that the other side stops waiting. A failure is ignored: the transfer
// then expires on its own.
func (r relay) release(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	_ = r.Close(ctx, transfer.Cancelled)
}

type senderRelay struct{ relay }

func (r senderRelay) AwaitAnswer(ctx context.Context) (transfer.Answer, error) {
	for {
		answer, err := r.c.AwaitTransferAnswer(ctx, r.id, r.token)
		if err != nil {
			return transfer.Answer{}, ended(err)
		}
		if answer != nil {
			// An answer without a ciphertext reaches the library as none, which
			// it takes for a mismatch.
			return transfer.Answer{Share: answer.Share, Ciphertext: answer.Ciphertext, Confirmation: answer.Confirmation}, nil
		}
	}
}

func (r senderRelay) Deliver(ctx context.Context, sealed []byte) error {
	return ended(r.c.PostTransferDelivery(ctx, r.id, r.token, sealed))
}

type receiverRelay struct{ relay }

func (r receiverRelay) Answer(ctx context.Context, answer transfer.Answer) error {
	return ended(r.c.PostTransferAnswer(ctx, r.id, r.token, api.TransferAnswer{
		Share: answer.Share, Ciphertext: answer.Ciphertext, Confirmation: answer.Confirmation,
	}))
}

func (r receiverRelay) AwaitDelivery(ctx context.Context) ([]byte, error) {
	for {
		sealed, err := r.c.AwaitTransferDelivery(ctx, r.id, r.token)
		if err != nil {
			return nil, ended(err)
		}
		if sealed != nil {
			return sealed, nil
		}
	}
}

// ended turns the relay's answers for a finished transfer into a
// *transfer.EndedError: 410 with its reason, and 404, since the server
// deletes a transfer shortly after it ends.
func ended(err error) error {
	var apiErr *api.Error
	if !errors.As(err, &apiErr) {
		return err
	}
	switch apiErr.Status {
	case http.StatusGone:
		reason, _ := apiErr.Details["reason"].(string)
		if reason == "" {
			reason = "expired"
		}
		return &transfer.EndedError{Reason: reason}
	case http.StatusNotFound:
		return &transfer.EndedError{Reason: "expired"}
	}
	return err
}
