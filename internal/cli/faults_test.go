package cli

import (
	"bytes"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// flaky passes requests on to a server and, as fault says, lets the answer
// get lost on its way back: whole, or after the first bytes of its body.
type flaky struct {
	proxy *httputil.ReverseProxy
	// fault is told the request and how many like it came before.
	fault func(kind string, before int) fault

	mu   sync.Mutex
	seen map[string]int
}

type fault int

const (
	none fault = iota
	loseAnswer
	cutBody
)

func newFlaky(t *testing.T, server string, fault func(kind string, before int) fault) string {
	t.Helper()
	target, err := url.Parse(server)
	if err != nil {
		t.Fatal(err)
	}
	f := &flaky{proxy: httputil.NewSingleHostReverseProxy(target), fault: fault, seen: map[string]int{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return srv.URL
}

func (f *flaky) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	kind := filepath.Base(r.URL.Path)
	f.mu.Lock()
	before := f.seen[kind]
	f.seen[kind]++
	f.mu.Unlock()
	fault := f.fault(kind, before)
	if fault == none {
		f.proxy.ServeHTTP(w, r)
		return
	}
	answer := httptest.NewRecorder()
	f.proxy.ServeHTTP(answer, r)
	if fault == cutBody && answer.Code < 300 {
		for name, values := range answer.Header() {
			w.Header()[name] = values
		}
		w.WriteHeader(answer.Code)
		_, _ = w.Write(answer.Body.Bytes()[:answer.Body.Len()/2])
		w.(http.Flusher).Flush()
	}
	panic(http.ErrAbortHandler)
}

// shareThrough shares files of random bytes and returns the link with its
// server replaced by proxy.
func shareThrough(t *testing.T, server, proxy string, content map[string][]byte, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	args := []string{"share", "--server", server, "--quiet"}
	for _, name := range names {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, content[name], 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, path)
	}
	stdout, stderr, code := runCLI(t, "", args...)
	if code != 0 {
		t.Fatalf("share: %s", stderr)
	}
	return strings.Replace(strings.TrimSpace(stdout), server, proxy, 1)
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		t.Fatal(err)
	}
	return b
}

// A one-time secret survives a lost answer to its opening and connections
// that break off while it is downloaded.
func TestAOneTimeSecretSurvivesABadConnection(t *testing.T) {
	server := fakeServer(t).URL
	content := map[string][]byte{"big.bin": randomBytes(t, 3<<20)}
	proxy := newFlaky(t, server, func(kind string, before int) fault {
		switch {
		case kind == "retrieval-session" && before == 0:
			return loseAnswer
		case kind == "blob" && before%2 == 0:
			return cutBody
		}
		return none
	})
	link := shareThrough(t, server, proxy, content, "big.bin")

	out := t.TempDir()
	if _, stderr, code := runCLI(t, "", "receive", link, "--yes", "--out", out); code != 0 {
		t.Fatalf("receive: %s", stderr)
	}
	got, err := os.ReadFile(filepath.Join(out, "big.bin"))
	if err != nil || !bytes.Equal(got, content["big.bin"]) {
		t.Errorf("read %d bytes, %v", len(got), err)
	}
	if left := namesIn(t, out); len(left) != 1 {
		t.Errorf("left in the directory: %q", left)
	}
}

// A download that fails for good leaves the files that are whole, nothing of
// the one it stopped in, and says that the secret can't be opened again.
func TestAFailedDownloadLeavesNoHalfFile(t *testing.T) {
	server := fakeServer(t).URL
	content := map[string][]byte{"a.txt": []byte("small and whole"), "big.bin": randomBytes(t, 3<<20)}
	proxy := newFlaky(t, server, func(kind string, before int) fault {
		if kind == "blob" && before > 0 { // the first range is the small file and the start of the big one
			return loseAnswer
		}
		return none
	})
	link := shareThrough(t, server, proxy, content, "a.txt", "big.bin")

	out := t.TempDir()
	_, stderr, code := runCLI(t, "", "receive", link, "--yes", "--out", out)
	if code == 0 || !strings.Contains(stderr, "can't be opened again") || !strings.Contains(stderr, "Saved before it stopped: a.txt (15 B), to "+out) {
		t.Errorf("code %d, stderr: %s", code, stderr)
	}
	if left := namesIn(t, out); len(left) != 1 || left[0] != "a.txt" {
		t.Errorf("left in the directory: %q, want a.txt alone", left)
	}
}

// What appears at a file's place while it is written is never replaced.
func TestAFileThatAppearsMeanwhileIsKept(t *testing.T) {
	for _, tc := range []struct {
		name string
		sink fileSink
		want map[string]string
	}{
		{"reusable", fileSink{}, map[string]string{"a.txt": "theirs"}},
		{"one-time", fileSink{oneTime: true}, map[string]string{"a.txt": "theirs", "a (2).txt": "mine"}},
		{"force", fileSink{force: true}, map[string]string{"a.txt": "mine"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := tc.sink
			sink.dir = t.TempDir()
			files := entries("a.txt")
			files[0].Size = 4
			if err := sink.prepare(files, nil); err != nil {
				t.Fatal(err)
			}
			w, err := sink.File(files[0])
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(sink.dir, "a.txt"), []byte("theirs"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, _ = io.WriteString(w, "mine")
			if err := w.Close(); (err != nil) != (tc.name == "reusable") {
				t.Errorf("Close() = %v", err)
			}
			if names := namesIn(t, sink.dir); len(names) != len(tc.want) {
				t.Errorf("in the directory: %q", names)
			}
			for name, want := range tc.want {
				if got, err := os.ReadFile(filepath.Join(sink.dir, name)); err != nil || string(got) != want {
					t.Errorf("%s holds %q, %v; want %q", name, got, err, want)
				}
			}
		})
	}
}
