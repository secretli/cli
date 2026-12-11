package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/secretli/cli/internal/share"
	"github.com/secretli/format/go/bundle"
)

type shareOptions struct {
	text         string
	name         string
	expires      string
	passwordFile string
	reusable     bool
	password     bool
	qr           bool
	clipboard    bool
	code         bool
}

func newShareCmd(e *env) *cobra.Command {
	var o shareOptions
	cmd := &cobra.Command{
		Use:   "share [files...]",
		Short: "Encrypt text or files and get a link",
		Long: `Encrypts text or files here and uploads only the ciphertext. Prints the link
to hand out, and the owner link, which can delete the secret and, for a
reusable one, tell whether it has been opened.

Files are given as arguments. Text comes from stdin, from --text, or, at a
terminal, from a prompt, which keeps it out of your shell history. "-"
shares stdin as a file named by --name.

--clipboard uses the clipboard instead of the terminal: at a terminal, with
no files and no --text, it shares the clipboard's text instead of asking
for it (with --name, as a file), and it puts the link on the clipboard
instead of printing it. The clipboard is cleared 45 seconds later. With
--code the code is still printed, since it is there to be read and typed.

Links open once unless --reusable is set, and expire after a day unless
--expires says otherwise. --code hands the link to another device with a
short code like 7-acid-rocket instead of printing it, and waits until it was
handed over: on the other device, run secretli receive with the code, or
type it at the server's /c page. The owner link stays here.`,
		Example: `  secretli share                          type or paste, then Ctrl-D
  pbpaste | secretli share                text from a pipe
  secretli share -c                       the clipboard's text in, the link out
  secretli share -t "hunter2"             text as an argument (lands in shell history)
  secretli share deploy.key notes.pdf     files
  pg_dump db | gzip | secretli share --name db.sql.gz
  secretli share report.pdf -e 4h --reusable -p --qr
  secretli share deploy.key --code        hand it over with a code like 7-acid-rocket
  secretli share -c --code                the clipboard's text, handed over with a code`,
		Args: cobra.ArbitraryArgs,
		RunE: run(func(cmd *cobra.Command, args []string) error {
			return e.share(cmd.Context(), o, args)
		}),
	}
	f := cmd.Flags()
	f.StringVarP(&o.text, "text", "t", "", "the text to share, instead of reading it from stdin")
	f.StringVarP(&o.name, "name", "n", "", "share stdin as a file with this name, instead of as text")
	f.StringVarP(&o.expires, "expires", "e", share.DefaultExpiration, "how long the link lives: "+strings.Join(share.Expirations, ", "))
	_ = cmd.RegisterFlagCompletionFunc("expires", cobra.FixedCompletions(share.Expirations, cobra.ShellCompDirectiveNoFileComp))
	f.BoolVar(&o.reusable, "reusable", false, "let the link open again and again until it expires")
	f.BoolVarP(&o.password, "password", "p", false, "protect the secret with a password (asked for, or SECRETLI_PASSWORD)")
	f.StringVar(&o.passwordFile, "password-file", "", "read the password from the first line of this file")
	f.BoolVar(&o.qr, "qr", false, "show the link as a QR code too")
	f.BoolVarP(&o.clipboard, "clipboard", "c", false, "the clipboard instead of the terminal: share its text, put the link on it")
	f.BoolVar(&o.code, "code", false, "hand the link to another device with a short code instead of printing it")
	return cmd
}

func (e *env) share(ctx context.Context, o shareOptions, args []string) error {
	if !share.ValidExpiration(o.expires) {
		return fmt.Errorf("--expires must be one of %s", strings.Join(share.Expirations, ", "))
	}
	if o.code && o.qr {
		return errors.New("--code hands the link over itself; leave out --qr")
	}
	if o.clipboard {
		if err := clipboard.Available(); err != nil {
			return fmt.Errorf("--clipboard: %w", err)
		}
	}
	// Before anything is read or uploaded: the link has to be one that
	// opens, which rules out http to another machine.
	server, err := share.Origin(e.server)
	if err != nil {
		return err
	}
	params := share.Params{Expiration: o.expires, Reusable: o.reusable}

	var closers []io.Closer
	defer func() {
		for _, c := range closers {
			_ = c.Close()
		}
	}()
	for _, arg := range args {
		if arg == "-" {
			data, err := e.readStdin(ctx)
			if err != nil {
				return err
			}
			name := o.name
			if name == "" {
				name = "stdin"
			}
			params.Files = append(params.Files, memorySource(name, data))
			continue
		}
		src, f, err := fileSource(arg)
		if err != nil {
			return err
		}
		closers = append(closers, f)
		params.Files = append(params.Files, src)
	}
	if o.text != "" && len(params.Files) > 0 {
		return errors.New("share text or files, not both at once")
	}
	if len(params.Files) == 0 {
		switch {
		case o.text != "":
			params.Text = []byte(o.text)
		case o.clipboard && e.stdinTTY:
			// The clipboard stands in for the prompt; a pipe or a file on
			// stdin is still what is shared.
			data, err := pasteSecret()
			if err != nil {
				return err
			}
			if o.name != "" {
				params.Files = []bundle.Source{memorySource(o.name, data)}
			} else {
				params.Text = data
			}
		case o.name != "":
			data, err := e.readStdin(ctx)
			if err != nil {
				return err
			}
			params.Files = []bundle.Source{memorySource(o.name, data)}
		case !e.stdinTTY:
			data, err := e.readStdin(ctx)
			if err != nil {
				return err
			}
			params.Text = data
		default:
			e.note("Type or paste the secret, then press Ctrl-D on an empty line.\n")
			data, err := e.readStdin(ctx)
			if err != nil {
				return err
			}
			// The Enter before Ctrl-D is not part of the secret.
			params.Text = bytes.TrimSuffix(bytes.TrimSuffix(data, []byte("\n")), []byte("\r"))
		}
	}
	if len(params.Files) == 0 && len(params.Text) == 0 {
		return share.ErrNothingToShare
	}

	password, err := passwordSource{flag: o.password, file: o.passwordFile}.resolve(ctx, e, false, true)
	if err != nil {
		return err
	}
	params.Password = password

	bar := e.progress("Uploading")
	params.Progress = bar.stages
	result, err := share.Share(ctx, e.client(server), params)
	bar.finish()
	if err != nil {
		return err
	}
	if o.code {
		return e.shareWithCode(ctx, result)
	}
	return e.printShared(result, o)
}

// shareWithCode tells about the new secret and keeps the owner link here,
// then hands the link to hand out over with a code.
func (e *env) shareWithCode(ctx context.Context, r *share.Result) error {
	if e.json {
		return e.handOver(ctx, r.Link.Recipient(), sharedJSON(r))
	}
	summary := fmt.Sprintf("Your secret is ready. %s\n\n%s\n\n  %s\n\n", shareSummary(r), ownerNote(r), r.Link.String())
	if e.stdoutTTY && !e.quiet {
		_, _ = fmt.Fprint(e.stdout, summary)
	} else {
		e.note("%s", summary)
	}
	return e.handOver(ctx, r.Link.Recipient(), nil)
}

func (e *env) readStdin(ctx context.Context) ([]byte, error) {
	data, err := interruptible(ctx, func() ([]byte, error) { return io.ReadAll(e.stdin) })
	if ctx.Err() != nil {
		if e.stdinTTY {
			// Typing stopped mid-line; what follows goes below it.
			_, _ = fmt.Fprintln(e.stderr)
		}
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("read stdin: %w", err)
	}
	return data, nil
}

// pasteSecret reads the clipboard for share --clipboard. It drops one final
// line break, which a paste tool may add of its own and open --clipboard
// leaves off, so that what share --clipboard shares, open --clipboard gives
// back.
func pasteSecret() ([]byte, error) {
	text, err := clipboard.Paste()
	if err != nil {
		return nil, fmt.Errorf("--clipboard: %w", err)
	}
	text = withoutFinalLineBreak(text)
	if text == "" {
		return nil, errors.New("--clipboard: the clipboard holds no text")
	}
	return []byte(text), nil
}

func memorySource(name string, data []byte) bundle.Source {
	return bundle.Source{Name: name, Type: typeFor(name), Size: int64(len(data)), Reader: bytes.NewReader(data)}
}

func fileSource(path string) (bundle.Source, *os.File, error) {
	info, err := os.Stat(path)
	if err != nil {
		return bundle.Source{}, nil, err
	}
	if info.IsDir() {
		return bundle.Source{}, nil, fmt.Errorf("%s is a directory; pack it first: tar cz %s | secretli share --name %s.tgz", path, path, filepath.Base(path))
	}
	f, err := os.Open(path) //nolint:gosec // the path is what the person asked to share
	if err != nil {
		return bundle.Source{}, nil, err
	}
	name := filepath.Base(path)
	return bundle.Source{Name: name, Type: typeFor(name), Size: info.Size(), Reader: f}, f, nil
}

func typeFor(name string) string {
	t := mime.TypeByExtension(filepath.Ext(name))
	if t == "" {
		return "application/octet-stream"
	}
	if semi := strings.Index(t, ";"); semi >= 0 {
		t = strings.TrimSpace(t[:semi])
	}
	return t
}

func (e *env) printShared(r *share.Result, o shareOptions) error {
	link := r.Link.Recipient().String()
	if o.qr {
		if err := printQR(e.stderr, link); err != nil {
			e.note("Couldn't draw the QR code: %v\n", err)
		}
	}
	// With the link on the clipboard, it is not printed as well; the owner
	// link is, as it exists nowhere else. Should copying fail, the link is
	// printed as usual.
	copied := false
	if o.clipboard {
		if err := e.copyAndClear(link, "the link"); err != nil {
			e.note("Couldn't copy to the clipboard (%v), so here it is.\n", err)
		} else {
			copied = true
		}
	}
	if e.json {
		return e.emitJSON(sharedJSON(r))
	}

	summary := shareSummary(r)
	if e.quiet || !e.stdoutTTY {
		if !copied {
			_, _ = fmt.Fprintln(e.stdout, link)
		}
		if !e.quiet {
			_, _ = fmt.Fprintf(e.stderr, "%s\n%s\n%s\n", summary, ownerNote(r), r.Link.String())
		}
		return nil
	}
	if copied {
		_, _ = fmt.Fprintf(e.stdout, "Your link is on the clipboard. %s\n\n%s\n\n  %s\n", summary, ownerNote(r), r.Link.String())
		return nil
	}
	_, _ = fmt.Fprintf(e.stdout, "Your link is ready. %s\n\n  %s\n\n%s\n\n  %s\n", summary, link, ownerNote(r), r.Link.String())
	return nil
}

// ownerNote says what the owner link is for. It shows whether a reusable
// secret has been opened; a one-time secret is gone once opened, and the
// server keeps nothing about it that could tell.
func ownerNote(r *share.Result) string {
	if r.Reusable {
		return "Owner link, keep it to yourself: it can delete the secret and shows whether it has been opened."
	}
	return "Owner link, keep it to yourself: it can delete the secret."
}

// shareSummary says how often a new secret opens and when it expires.
func shareSummary(r *share.Result) string {
	opens := "Opens once"
	if r.Reusable {
		opens = "Opens until it expires"
	}
	return fmt.Sprintf("%s, expires %s.", opens, formatMoment(r.ExpiresAt, time.Now()))
}

// sharedJSON is a new secret as --json prints it.
func sharedJSON(r *share.Result) map[string]any {
	opens := "once"
	if r.Reusable {
		opens = "until_expiry"
	}
	out := map[string]any{
		"link":       r.Link.Recipient().String(),
		"owner_link": r.Link.String(),
		"expires_at": r.ExpiresAt.UTC(),
		"opens":      opens,
		"password":   r.PasswordProtected,
		"kind":       r.Kind,
		"size":       r.Size,
	}
	if r.Kind == share.KindFiles {
		out["files"] = r.Names
	}
	return out
}
