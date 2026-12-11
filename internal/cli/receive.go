package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/spf13/cobra"

	"github.com/secretli/cli/internal/share"
	"github.com/secretli/cli/internal/share/api"
	"github.com/secretli/format/go/transfer"
)

type receiveOptions struct {
	openOptions
	linkOnly bool
}

func newReceiveCmd(e *env) *cobra.Command {
	var o receiveOptions
	cmd := &cobra.Command{
		Use:   "receive [link or code]",
		Short: "Open a secret from a link or a code: text to stdout, files to disk",
		Long: `Opens a secret from a link, or from a short code like 7-acid-rocket that
another device shows with secretli share --code or "Send with a code" in the
web app. Text is written to stdout exactly as it was shared; files are saved
to the current directory, or to --out, and never overwrite anything unless
--force is given. At a terminal, control characters in the text, which could
steer the terminal, are shown as a replacement character, and you are told;
--clipboard, or stdout to a file or pipe, gives the exact text.

Of a secret with several files, at a terminal, the files are listed and you
are asked which to save: Enter saves them all, and numbers, ranges and
names or patterns pick some, as in 2, 1 3, 1-2 or *.jpg. --stdout asks for
the one to write. With --yes or --json, or where there is no terminal to
ask on, nothing is asked: every file is saved, and --stdout needs a secret
of a single file.

--clipboard uses the clipboard instead of the terminal: without an argument
or a pipe, the link is taken from it instead of asked for, and text goes to
it instead of the terminal, without its final line break, so it never shows
in the terminal or its scrollback. The clipboard is cleared 45 seconds
later, unless something else was copied by then. Files are saved as usual,
and --json still prints the text. A code is never taken from the clipboard.

Opening a one-time secret is what uses it up, so the secret is described
first and you are asked before it is opened. --yes opens it without asking,
and is needed where there is no terminal to ask on. Reusable secrets open
right away. A code works once: answering no prints the link it brought,
which still works, and --link prints that link instead of opening it.

Typing a code is forgiving: "7 acid rocket", "7-ACID-ROCKET" and "7-aci-roc"
all work. A wrong code ends the transfer on both sides; ask for a new one.
Without an argument the link or code is read from stdin, or asked for at a
terminal without showing it, which keeps it out of your shell history and
the scrollback.`,
		Example: `  secretli receive 'https://secretli.app/s#…'
  secretli receive 7-acid-rocket
  secretli receive 7 acid rocket --out ./received
  secretli receive 'https://secretli.app/s#…' --stdout > backup.tgz
  secretli receive 7-acid-rocket --link    print the link instead of opening it
  secretli receive -c                      the link from the clipboard, the text back on it
  pbpaste | secretli receive`,
		Args:              cobra.ArbitraryArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: run(func(cmd *cobra.Command, args []string) error {
			return e.receive(cmd.Context(), o, args)
		}),
	}
	addOpenFlags(cmd, &o.openOptions)
	cmd.Flags().BoolVar(&o.linkOnly, "link", false, "with a code, print the link it brings instead of opening it")
	return cmd
}

func (e *env) receive(ctx context.Context, o receiveOptions, args []string) error {
	if err := checkClipboard(o.clipboard); err != nil {
		return err
	}
	link, code, err := e.receiveArg(ctx, args, o.clipboard)
	if err != nil {
		return err
	}
	if link == nil {
		return e.receiveCode(ctx, o, code)
	}
	if o.linkOnly {
		return errors.New("--link prints the link a code brings; this is a link already")
	}
	err = e.openLink(ctx, o.openOptions, *link)
	if errors.Is(err, errNotOpened) {
		e.note("Not opened; the link still works.\n")
		return &exitWith{code: ExitError}
	}
	return err
}

// receiveCode takes the link another device hands over with a code, then
// opens it, or with --link prints it.
func (e *env) receiveCode(ctx context.Context, o receiveOptions, code transfer.Code) error {
	// A code works once: find out now whether what it brings could be
	// opened, rather than lose the link after the transfer.
	if !o.yes && !o.linkOnly && !e.canAsk() {
		return errors.New("receive asks before it opens a one-time secret, and there is no terminal to ask on; use --yes to open it anyway, or --link to print the link")
	}
	server, err := share.Origin(e.server)
	if err != nil {
		return err
	}
	raw, err := share.ReceiveWithCode(ctx, e.client(server), code)
	if err != nil {
		return describeReceiveError(err)
	}
	link, err := share.ParseLink(raw)
	if err != nil {
		return errors.New("the code delivered something that isn't a Secretli link")
	}
	// The web app opens only links for its own site; so does this.
	if got, err := share.Origin(link.Origin); err != nil || got != server {
		return fmt.Errorf("the code delivered a link for another server, %s; it was not opened", link.Origin)
	}
	if o.linkOnly {
		if o.clipboard {
			return e.copySecret(link.String(), "the link")
		}
		return e.printLink(link)
	}
	// The code is used up; if the secret is not opened, the link is the
	// only way back to it.
	err = e.openLink(ctx, o.openOptions, link)
	switch {
	case errors.Is(err, errNotOpened):
		e.note("Not opened. Here is the link, which still works:\n")
	default:
		return err
	}
	if err := e.printLink(link); err != nil {
		return err
	}
	return &exitWith{code: ExitError}
}

func (e *env) printLink(link share.Link) error {
	if e.json {
		return e.emitJSON(map[string]any{"link": link.String()})
	}
	_, _ = fmt.Fprintln(e.stdout, link.String())
	return nil
}

// receiveArg takes a link or a code from the arguments, which may be the
// code's parts, from stdin, or from a prompt; with fromClipboard, a link
// from the clipboard instead of the prompt. One of link and code is set.
func (e *env) receiveArg(ctx context.Context, args []string, fromClipboard bool) (*share.Link, transfer.Code, error) {
	raw := strings.Join(args, " ")
	switch {
	case raw != "":
	case !e.stdinTTY:
		line, err := e.stdinLine(ctx, "no link or code given, and nothing on stdin")
		if err != nil {
			return nil, transfer.Code{}, err
		}
		raw = line
	case fromClipboard:
		link, err := linkFromClipboard()
		if err != nil {
			return nil, transfer.Code{}, err
		}
		return &link, transfer.Code{}, nil
	default:
		t, err := e.terminal()
		if err != nil {
			return nil, transfer.Code{}, errors.New("no link or code given")
		}
		defer t.close()
		// A link is the key, and a code's words are the key to the
		// transfer, so neither is shown.
		if raw, err = t.askSecret(ctx, "Paste the link or type the code (not shown): "); err != nil {
			return nil, transfer.Code{}, err
		}
	}
	raw = strings.TrimSpace(raw)
	if looksLikeLink(raw) {
		link, err := parseLink(raw)
		if err != nil {
			return nil, transfer.Code{}, err
		}
		return &link, transfer.Code{}, nil
	}
	code, err := parseCode(raw)
	return nil, code, err
}

// looksLikeLink tells a link from a code, which is a number and words.
func looksLikeLink(raw string) bool {
	return strings.ContainsAny(raw, "/#:.")
}

func parseCode(raw string) (transfer.Code, error) {
	code, err := transfer.ParseCode(raw)
	if unknown, ok := errors.AsType[*transfer.UnknownWordError](err); ok {
		return transfer.Code{}, explain(err, fmt.Sprintf("%q isn't a code word; check the spelling", unknown.Word))
	}
	if err != nil {
		return transfer.Code{}, explain(err, "expected a link, https://host/s#…, or a code like 7-acid-rocket: a number and two words")
	}
	return code, nil
}

// describeReceiveError says what went wrong on the receiving side.
func describeReceiveError(err error) error {
	ended, isEnded := errors.AsType[*transfer.EndedError](err)
	switch {
	case errors.Is(err, share.ErrNoSuchTransfer):
		return explain(err, "no transfer with that number; check the code, or ask for a new one")
	case errors.Is(err, share.ErrTransferClaimed):
		return explain(err, "that code was already used; ask for a new one")
	case errors.Is(err, share.ErrTooOld):
		// The transfer was not taken: the same code works once this is newer.
		return explain(err, "this secretli is too old to receive with this code; "+howToUpdate+" and try the code again")
	case errors.Is(err, share.ErrPeerTooOld):
		return explain(err, "the sender's secretli is out of date; ask them to update it, or to reload the page in a browser, and to send a new code")
	case errors.Is(err, transfer.ErrCodeMismatch):
		return explain(err, "the code didn't match; ask for a new code")
	case isEnded && ended.Reason == "cancelled":
		return explain(err, "the sender stopped the transfer")
	case isEnded:
		return explain(err, "the code expired; ask for a new one")
	case api.IsStatus(err, http.StatusTooManyRequests):
		return explain(err, "too many attempts; wait a minute and try again")
	}
	return err
}
