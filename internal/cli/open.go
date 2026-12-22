package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/secretli/cli/internal/share"
	"github.com/secretli/format/go/bundle"
)

type openOptions struct {
	out          string
	toStdout     bool
	force        bool
	password     bool
	passwordFile string
	yes          bool
	clipboard    bool
}

// errNotOpened is a one-time secret the person chose not to open yet.
var errNotOpened = errors.New("not opened")

// addOpenFlags adds what opening a secret takes.
func addOpenFlags(cmd *cobra.Command, o *openOptions) {
	f := cmd.Flags()
	f.StringVarP(&o.out, "out", "o", ".", "the directory files are saved to")
	f.BoolVar(&o.toStdout, "stdout", false, "write a single file to stdout instead of saving it")
	f.BoolVar(&o.force, "force", false, "replace files that already exist with the new ones")
	f.BoolVarP(&o.password, "password", "p", false, "the secret has a password (asked for, or SECRETLI_PASSWORD)")
	f.StringVar(&o.passwordFile, "password-file", "", "read the password from the first line of this file")
	f.BoolVarP(&o.yes, "yes", "y", false, "open a one-time secret without asking; needed when not at a terminal")
	f.BoolVarP(&o.clipboard, "clipboard", "c", false, "the clipboard instead of the terminal: the link from it, the text (or with --link the link) to it")
	_ = cmd.MarkFlagDirname("out")
}

// checkClipboard refuses --clipboard without a clipboard. It runs before the
// link or the code is taken, so that nothing is used up for a refusal.
func checkClipboard(on bool) error {
	if !on {
		return nil
	}
	if err := clipboard.Available(); err != nil {
		return fmt.Errorf("--clipboard: %w", err)
	}
	return nil
}

// openLink describes the secret behind a link, then opens it.
func (e *env) openLink(ctx context.Context, o openOptions, link share.Link) error {
	c := e.client(link.Origin)
	now := time.Now()
	info, err := share.Inspect(ctx, c, link)
	if err != nil {
		return err
	}
	e.say("%s\n", describeInfo(info, link.IsOwner(), now))
	if !info.Reusable && !o.yes {
		if err := e.confirmOpen(ctx, link.IsOwner()); err != nil {
			return err
		}
	}

	source := passwordSource{flag: o.password, file: o.passwordFile}
	password, err := source.resolve(ctx, e, info.PasswordProtected, false)
	if err != nil {
		if info.PasswordProtected {
			return fmt.Errorf("%w: %w", share.ErrPasswordRequired, err)
		}
		return err
	}

	sink := &fileSink{e: e, dir: o.out, toStdout: o.toStdout, force: o.force, ask: !o.yes && !e.json, oneTime: !info.Reusable}
	bar := e.progress("Downloading and decrypting…")
	for attempt := 1; ; attempt++ {
		opened, err := share.Open(ctx, c, link, password, sink, bar.update)
		bar.finish()
		if err == nil {
			return e.printOpened(opened, sink, o.clipboard)
		}
		if len(sink.saved) > 0 && !sink.toStdout {
			e.note("Saved before it stopped: %s, to %s.\n", sink.savedNames(), sink.dir)
		}
		// A mistyped password doesn't use the secret up, but the server
		// counts it, and at the last one it takes deletes the secret. Ask
		// again at a terminal, saying how many are left.
		var wrong *share.WrongPasswordError
		if errors.As(err, &wrong) && wrong.AttemptsLeft != 0 && source.file == "" && os.Getenv("SECRETLI_PASSWORD") == "" && attempt < 3 {
			if t, terr := e.terminal(); terr == nil {
				if left := wrong.Left(); left != "" {
					e.note("Wrong password, %s. Try again.\n", left)
				} else {
					e.note("Wrong password. Try again.\n")
				}
				password, err = t.askSecret(ctx, "Password: ")
				t.close()
				if err == nil && password != "" {
					continue
				}
			}
		}
		return err
	}
}

// confirmOpen asks before a one-time secret is used up, which cannot be
// undone. It returns errNotOpened for a no; without a terminal to ask on,
// --yes has to answer.
func (e *env) confirmOpen(ctx context.Context, owner bool) error {
	t, err := e.terminal()
	if err != nil {
		return errors.New("this secret opens only once; use --yes to open it without being asked")
	}
	defer t.close()
	warning := "It opens only once; after that the link stops working."
	if owner {
		warning = "It opens only once, so the person you sent it to won't be able to."
	}
	ok, err := t.confirm(ctx, "Open it now? "+t.paint(yellow, warning))
	if err != nil {
		return err
	}
	if !ok {
		return errNotOpened
	}
	return nil
}

// errNoLinkOnClipboard is --clipboard without a link on the clipboard. What
// is there instead may be a secret, so it is never shown.
var errNoLinkOnClipboard = errors.New("--clipboard: the clipboard holds no Secretli link")

// linkArg takes the link from the arguments, from stdin, or from a prompt;
// with fromClipboard, from the clipboard instead of the prompt.
func (e *env) linkArg(ctx context.Context, args []string, fromClipboard bool) (share.Link, error) {
	raw := ""
	switch {
	case len(args) == 1:
		raw = args[0]
	case !e.stdinTTY:
		line, err := e.stdinLine(ctx, "no link given, and nothing on stdin")
		if err != nil {
			return share.Link{}, err
		}
		raw = line
	case fromClipboard:
		return linkFromClipboard()
	default:
		t, err := e.terminal()
		if err != nil {
			return share.Link{}, errors.New("no link given")
		}
		defer t.close()
		// The link is the key: like a password, it isn't shown, so that it
		// stays out of the scrollback and any recording of the session.
		if raw, err = t.askSecret(ctx, "Paste the link (not shown): "); err != nil {
			return share.Link{}, err
		}
	}
	return parseLink(raw)
}

func parseLink(raw string) (share.Link, error) {
	link, err := share.ParseLink(raw)
	if err != nil {
		return share.Link{}, fmt.Errorf("%w: expected https://host/s#… as the web app prints it", err)
	}
	return link, nil
}

// stdinLine reads the first line of stdin; none is an error that says so.
func (e *env) stdinLine(ctx context.Context, none string) (string, error) {
	line, err := interruptible(ctx, func() (string, error) { return bufio.NewReader(e.stdin).ReadString('\n') })
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil && (!errors.Is(err, io.EOF) || line == "") {
		return "", errors.New(none)
	}
	return line, nil
}

// linkFromClipboard takes a link from the clipboard. Anything else there
// may be a secret, so it is never shown.
func linkFromClipboard() (share.Link, error) {
	text, err := clipboard.Paste()
	if err != nil {
		return share.Link{}, fmt.Errorf("--clipboard: %w", err)
	}
	link, err := share.ParseLink(strings.TrimSpace(text))
	if err != nil {
		return share.Link{}, errNoLinkOnClipboard
	}
	return link, nil
}

// fileSink writes a text secret to stdout and files to a directory, or a
// single file to stdout.
type fileSink struct {
	e        *env
	dir      string
	toStdout bool
	force    bool
	// ask allows asking which of several files to save, at a terminal.
	ask bool
	// oneTime is a secret whose files are gone once it is opened.
	oneTime bool

	text  []byte
	saved []savedFile
	// paths is where each chosen file goes, by its index in the bundle,
	// settled before anything is written.
	paths map[int]string
}

type savedFile struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	Path string `json:"path,omitempty"`
}

// Choose picks the files to save: every one, or, at a terminal and when
// there are several, the ones named in the answer. Before anything is
// written it checks that none of the chosen files would overwrite one.
func (s *fileSink) Choose(ctx context.Context, files []bundle.Entry, deadline time.Time) ([]int, error) {
	var t *terminal
	if s.ask && len(files) > 1 {
		if tt, err := s.e.terminal(); err == nil {
			t = tt
			defer t.close()
		}
	}
	if s.toStdout {
		switch {
		case len(files) == 1:
			return nil, nil
		case t == nil:
			return nil, fmt.Errorf("--stdout is for a single file, and this secret has %d", len(files))
		}
		return s.pick(ctx, t, files, deadline, "Which one? ", func(chosen []int) error {
			if len(chosen) != 1 {
				return errors.New("--stdout writes a single file; pick one")
			}
			return nil
		})
	}
	if t == nil {
		return nil, s.prepare(files, nil)
	}
	return s.pick(ctx, t, files, deadline, "Save which? [Enter = all, or e.g. 2 · 1 3 · 1-2 · *.jpg] ", func(chosen []int) error {
		return s.prepare(files, chosen)
	})
}

// pick lists the files on the terminal and asks until the answer names
// files that check accepts. Of a one-time secret, it says first that the
// files not saved are gone, and by when they have to be saved, if the
// download goes on after the question.
func (s *fileSink) pick(ctx context.Context, t *terminal, files []bundle.Entry, deadline time.Time, question string, check func(chosen []int) error) ([]int, error) {
	listFiles(t.out, files)
	if s.oneTime {
		when := "now"
		if !deadline.IsZero() {
			when = "by " + formatBy(deadline, time.Now())
		}
		_, _ = fmt.Fprintln(t.out, t.paint(yellow, "Files you don't save "+when+" are gone with this one-time secret."))
	}
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = f.Name
	}
	for {
		answer, err := t.askLine(ctx, question)
		if err != nil {
			return nil, err
		}
		chosen, err := pickFiles(answer, names)
		if err == nil {
			err = check(chosen)
		}
		if err == nil {
			return chosen, nil
		}
		_, _ = fmt.Fprintln(t.out, err)
	}
}

// prepare makes the output directory and settles where each of the
// chosen files, nil meaning all, goes: under its name as diskName makes
// it, numbered when another file of the bundle got that name first, so
// that every one can be written. A name that exists on disk is refused for
// a reusable secret, which can be opened again; a one-time secret is used
// up by now, so its file takes the next number that is free instead. With
// --force a file is replaced, but no directory. All of this is settled
// before anything is written, since a stop half-way would lose the rest.
func (s *fileSink) prepare(files []bundle.Entry, chosen []int) error {
	if err := os.MkdirAll(s.dir, 0o750); err != nil {
		return fmt.Errorf("create %s: %w", s.dir, err)
	}
	if chosen == nil {
		chosen = make([]int, len(files))
		for i := range chosen {
			chosen[i] = i
		}
	}
	paths := make(map[int]string, len(chosen))
	// Names already given, in lower case: APFS and NTFS ignore case.
	given := make(map[string]bool, len(chosen))
	for _, i := range chosen {
		base := diskName(files[i].Name)
		name, n := base, 2
		for ; given[strings.ToLower(name)]; n++ {
			name = numbered(base, n)
		}
		path := filepath.Join(s.dir, name)
		info, err := os.Lstat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return err
		case s.force:
			if info.IsDir() {
				return fmt.Errorf("%s is a directory; use --out for another directory", path)
			}
		case s.oneTime:
			if path, err = s.freePath(base, n, given); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%s exists; use --force to overwrite, or --out for another directory", path)
		}
		given[strings.ToLower(filepath.Base(path))] = true
		paths[files[i].Index] = path
	}
	s.paths = paths
	return nil
}

// freePath is the first of base's numbered names, from n on, that no other
// file of the bundle has and nothing on disk takes. Lstat: a link counts as
// there, even one that leads nowhere.
func (s *fileSink) freePath(base string, n int, given map[string]bool) (string, error) {
	for ; ; n++ {
		name := numbered(base, n)
		if given[strings.ToLower(name)] {
			continue
		}
		path := filepath.Join(s.dir, name)
		_, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return path, nil
		}
		if err != nil {
			return "", err
		}
	}
}

func (s *fileSink) Text(text []byte) error {
	s.text = text
	return nil
}

func (s *fileSink) File(f bundle.Entry) (io.WriteCloser, error) {
	if s.toStdout {
		s.saved = append(s.saved, savedFile{Name: f.Name, Size: f.Size})
		return nopWriteCloser{s.e.stdout}, nil
	}
	path, ok := s.paths[f.Index]
	if !ok {
		return nil, fmt.Errorf("%s was not among the files to save", printable(f.Name))
	}
	// Written under another name next to its place, so that a file has its
	// own name only once it is whole.
	part, err := os.CreateTemp(s.dir, ".secretli-*.part") // readable by its owner alone
	if err != nil {
		return nil, err
	}
	return &partFile{sink: s, entry: f, path: path, file: part}, nil
}

// partFile is a file on its way to its place.
type partFile struct {
	sink    *fileSink
	entry   bundle.Entry
	path    string
	file    *os.File
	written int64
}

func (p *partFile) Write(b []byte) (int, error) {
	n, err := p.file.Write(b)
	p.written += int64(n)
	return n, err
}

// Close gives the file its name if all of it was written, and removes what
// there is otherwise: the download failed or was interrupted.
func (p *partFile) Close() error {
	err := p.file.Close()
	if err == nil && p.written == p.entry.Size {
		var path string
		if path, err = p.sink.place(p.file.Name(), p.path); err == nil {
			p.sink.saved = append(p.sink.saved, savedFile{Name: p.entry.Name, Size: p.entry.Size, Path: path})
			return nil
		}
	}
	_ = os.Remove(p.file.Name())
	return err
}

// place moves a finished file to its path and returns where it went. With
// --force it replaces what is there rather than writing into it: a link
// would carry the content elsewhere, and a hard link would change another
// file as well. Without, it never replaces anything, not even what appeared
// there since prepare looked: a reusable secret's file is refused then, and
// a one-time secret's, which exists nowhere else, takes the next free name.
func (s *fileSink) place(part, path string) (string, error) {
	if s.force {
		return path, os.Rename(part, path)
	}
	for {
		err := moveToFree(part, path)
		if !errors.Is(err, fs.ErrExist) {
			return path, err
		}
		if !s.oneTime {
			return "", fmt.Errorf("%s exists; use --force to overwrite, or --out for another directory", path)
		}
		given := make(map[string]bool, len(s.paths))
		for _, other := range s.paths {
			given[strings.ToLower(filepath.Base(other))] = true
		}
		if path, err = s.freePath(filepath.Base(path), 2, given); err != nil {
			return "", err
		}
	}
}

// moveToFree moves a file to a path that nothing takes, or fails with
// fs.ErrExist. Rename would replace what is there; making a second link
// under the new name and dropping the first does not.
func moveToFree(part, path string) error {
	err := os.Link(part, path)
	if err == nil {
		return os.Remove(part)
	}
	if errors.Is(err, fs.ErrExist) {
		return fs.ErrExist
	}
	// No hard links here, as on a memory stick: look, then rename.
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			return fs.ErrExist
		}
		return err
	}
	return os.Rename(part, path)
}

// writeText prints a text secret: into a pipe or a file exactly as it was
// shared, and at a terminal without control characters, which could steer
// it, saying so if there were any.
func (e *env) writeText(text []byte) error {
	if !e.stdoutTTY {
		_, err := e.stdout.Write(text)
		return err
	}
	shown, changed := printableText(text)
	if _, err := io.WriteString(e.stdout, shown); err != nil {
		return err
	}
	if shown != "" && !strings.HasSuffix(shown, "\n") {
		_, _ = fmt.Fprintln(e.stdout)
	}
	if changed {
		// Even with --quiet: what was printed is not quite the secret.
		_, _ = fmt.Fprint(e.stderr, "The secret holds control characters, shown as \uFFFD; --clipboard, or stdout to a file or pipe, gives the exact text.\n")
	}
	return nil
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func (e *env) printOpened(opened *share.Opened, sink *fileSink, copyText bool) error {
	if e.json {
		out := map[string]any{
			"kind":       opened.Info.Kind,
			"reusable":   opened.Info.Reusable,
			"password":   opened.Info.PasswordProtected,
			"expires_at": opened.Info.ExpiresAt.UTC(),
			"created_at": opened.Info.CreatedAt.UTC(),
		}
		if opened.Info.Kind == share.KindText && sink.text != nil {
			out["text"] = string(sink.text)
		} else {
			out["files"] = sink.saved
		}
		return e.emitJSON(out)
	}
	if opened.Info.Kind == share.KindText && sink.text != nil {
		if copyText {
			return e.copySecret(string(sink.text), "the secret")
		}
		return e.writeText(sink.text)
	}
	if sink.toStdout {
		return nil
	}
	e.done("Saved %s to %s.\n", sink.savedNames(), sink.dir)
	return nil
}

// savedNames lists the saved files, with the name on disk where it differs.
func (s *fileSink) savedNames() string {
	names := make([]string, 0, len(s.saved))
	for _, f := range s.saved {
		name := printable(f.Name)
		if saved := filepath.Base(f.Path); saved != f.Name {
			name += " as " + printable(saved)
		}
		names = append(names, fmt.Sprintf("%s (%s)", name, formatSize(f.Size)))
	}
	return strings.Join(names, ", ")
}
