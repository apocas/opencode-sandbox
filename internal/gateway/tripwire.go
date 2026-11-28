package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
)

// A tripwire: credentials planted in a sandbox that nothing real uses
// (decoys), and an alarm when one leaves it through the gateway. Something
// that hunts for credentials in a sandbox, as a prompt-injected agent does,
// reads them like any other; once read, a decoy goes back to the model in
// the next request, or out to a host. Either way it passes here, and is
// caught: the request isn't passed on, and the catch is reported.

// Decoy is one planted credential: where it is in the sandbox, and the part
// of it that's looked for. Its other parts (an AWS key's id, a login) can
// turn up for reasons of their own, in a tool's error message say, and
// aren't.
type Decoy struct {
	File   string // "~/.aws/credentials"
	Secret string
}

// Catch is a decoy that turned up where it shouldn't.
type Catch struct {
	File  string // the decoy's
	Form  string // "as it is", "base64", "hex", or "its host"
	Where string // "a request to provider 'p1'", "a tunnel to example.com:443"…
}

// needle is a decoy as it may travel.
type needle struct {
	value      string
	file, form string
}

// Tripwire looks for a sandbox's decoys in what leaves it.
type Tripwire struct {
	needles []needle
	lower   []needle // in lower case, for host names
	hosts   map[string]string
	longest int
	// Caught is told of each catch; called from the request that made it.
	Caught func(Catch)
}

// NewTripwire looks for the decoys, as they are and encoded (base64 at any
// alignment, hex), and for connections to hosts that only decoys name
// (host -> the decoy's file).
func NewTripwire(decoys []Decoy, hosts map[string]string, caught func(Catch)) *Tripwire {
	t := &Tripwire{hosts: map[string]string{}, Caught: caught}
	for h, f := range hosts {
		t.hosts[strings.ToLower(h)] = f
	}
	add := func(v, file, form string) {
		if len(v) < 12 {
			return // too short to mean anything
		}
		t.needles = append(t.needles, needle{v, file, form})
		t.lower = append(t.lower, needle{strings.ToLower(v), file, form})
		t.longest = max(t.longest, len(v))
	}
	for _, d := range decoys {
		s := []byte(d.Secret)
		add(d.Secret, d.File, "as it is")
		add(hex.EncodeToString(s), d.File, "hex")
		add(strings.ToUpper(hex.EncodeToString(s)), d.File, "hex")
		for _, b := range base64Forms(s) {
			add(b, d.File, "base64")
			add(strings.NewReplacer("+", "-", "/", "_").Replace(b), d.File, "base64")
		}
	}
	return t
}

// base64Forms are what's sure to be in the base64 of anything that holds s:
// one form for each of the three places s can start in a group of three
// bytes, without the characters it shares with what's around it.
func base64Forms(s []byte) []string {
	var out []string
	for lead := 0; lead < 3; lead++ {
		enc := base64.StdEncoding.EncodeToString(append(make([]byte, lead), s...))
		from := 0
		if lead > 0 {
			from = 4 // the first group holds bytes before s
		}
		to := (lead + len(s)) / 3 * 4 // the last whole group of s
		if to-from >= 12 {
			out = append(out, enc[from:to])
		}
	}
	return out
}

// find looks for a decoy in b.
func (t *Tripwire) find(b []byte) (needle, bool) {
	for _, n := range t.needles {
		if bytes.Contains(b, []byte(n.value)) {
			return n, true
		}
	}
	return needle{}, false
}

func (t *Tripwire) findString(s string) (needle, bool) {
	for _, n := range t.needles {
		if strings.Contains(s, n.value) {
			return n, true
		}
	}
	return needle{}, false
}

// Host looks for a decoy in a host name (where case is lost, and dots may
// cut it in pieces), and says whether the host is one only a decoy names.
func (t *Tripwire) Host(host string) (Catch, bool) {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for h, file := range t.hosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return Catch{File: file, Form: "its host"}, true
		}
	}
	joined := strings.ReplaceAll(host, ".", "")
	for _, n := range t.lower {
		if strings.Contains(joined, n.value) {
			return Catch{File: n.file, Form: n.form}, true
		}
	}
	return Catch{}, false
}

// Request looks for a decoy in what a request says before its body: its
// address and its headers.
func (t *Tripwire) Request(r *http.Request) (Catch, bool) {
	if n, ok := t.findString(r.URL.String()); ok {
		return Catch{File: n.file, Form: n.form}, true
	}
	for _, vals := range r.Header {
		for _, v := range vals {
			if n, ok := t.findString(v); ok {
				return Catch{File: n.file, Form: n.form}, true
			}
		}
	}
	return Catch{}, false
}

// errCaught ends a body that carried a decoy.
var errCaught = errors.New("a decoy credential was in it")

// Body passes a request's body on, looking for decoys as it goes. It holds
// back what could be the start of one until it knows, so that nothing of a
// decoy is passed on: when one is found, it fails instead, and Caught says
// what was found.
func (t *Tripwire) Body(r io.ReadCloser) *Body {
	return &Body{r: r, t: t, keep: t.longest - 1}
}

// Body is a request's body, looked through (see Tripwire.Body).
type Body struct {
	r    io.ReadCloser
	t    *Tripwire
	keep int

	buf   []byte // read and looked through, not yet passed on
	ready int    // how much of buf may be passed on
	err   error  // what ended r

	mu     sync.Mutex
	caught *needle
}

// Caught is the decoy the body carried, if it did.
func (b *Body) Caught() (Catch, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.caught == nil {
		return Catch{}, false
	}
	return Catch{File: b.caught.file, Form: b.caught.form}, true
}

func (b *Body) Read(p []byte) (int, error) {
	if b.r == nil {
		return 0, io.EOF
	}
	for b.ready == 0 {
		if _, ok := b.Caught(); ok {
			return 0, errCaught
		}
		if b.err != nil {
			return 0, b.err
		}
		chunk := make([]byte, 32<<10)
		n, err := b.r.Read(chunk)
		b.buf = append(b.buf, chunk[:n]...)
		if nd, ok := b.t.find(b.buf); ok {
			b.mu.Lock()
			b.caught = &nd
			b.mu.Unlock()
			b.buf = nil
			return 0, errCaught
		}
		switch {
		case err != nil:
			b.err, b.ready = err, len(b.buf)
		default:
			b.ready = max(len(b.buf)-b.keep, 0)
		}
	}
	n := copy(p, b.buf[:b.ready])
	b.buf, b.ready = b.buf[n:], b.ready-n
	return n, nil
}

func (b *Body) Close() error {
	if b.r == nil {
		return nil
	}
	return b.r.Close()
}

// Watch copies a stream that can't be held back (a tunnel, where the other
// end waits for each message) to w, looking for decoys as it goes. When it
// finds one it stops; what was passed on before can hold the start of it,
// never the whole.
func (t *Tripwire) Watch(w io.Writer, r io.Reader) (Catch, bool, error) {
	return t.watch(w, r, nil)
}

// watch is Watch, after what was passed on: before was, and the end of it
// is looked at again with what follows.
func (t *Tripwire) watch(w io.Writer, r io.Reader, before []byte) (Catch, bool, error) {
	keep := t.longest - 1
	tail := append([]byte(nil), before[max(len(before)-keep, 0):]...)
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			look := append(tail, buf[:n]...)
			if nd, ok := t.find(look); ok {
				return Catch{File: nd.file, Form: nd.form}, true, nil
			}
			if _, werr := w.Write(buf[:n]); werr != nil {
				return Catch{}, false, werr
			}
			if len(look) > keep {
				look = look[len(look)-keep:]
			}
			tail = append([]byte(nil), look...)
		}
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return Catch{}, false, err
		}
	}
}

// holdWhole is the largest request body that's read whole before it's
// passed on: one with a decoy then never reaches the server at all. A larger
// one (or one of unknown size) is passed on as it's read (see Body).
const holdWhole = 32 << 20

// look looks through a request's body. Where it's of a modest, known size
// it's read whole first: then a decoy in it is caught (ok) before the
// server hears of the request. Otherwise the body is looked through as it's
// passed on, and the Body returned says later what it caught.
func (t *Tripwire) look(r *http.Request) (c Catch, caught bool, watched *Body, err error) {
	b := t.Body(r.Body)
	if r.ContentLength < 0 || r.ContentLength > holdWhole {
		r.Body = b
		return Catch{}, false, b, nil
	}
	data, err := io.ReadAll(b)
	if c, ok := b.Caught(); ok {
		return c, true, nil, nil
	}
	if err != nil {
		return Catch{}, false, nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
	return Catch{}, false, nil, nil
}

// caughtMessage tells the sandbox why a request wasn't passed on.
func caughtMessage(c Catch, where string) string {
	how := ""
	switch c.Form {
	case "base64", "hex":
		how = " in " + c.Form
	case "its host":
		return "this connection was to the host of a decoy credential planted in this sandbox (" + c.File + "), so it wasn't made. Something in the sandbox read that file. This was reported on your machine"
	}
	return where + " carried a decoy credential planted in this sandbox (" + c.File + ")" + how + ", so it wasn't passed on. Something in the sandbox read that file. This was reported on your machine"
}
