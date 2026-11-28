package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"
)

const (
	awsSecret = "Qx7Lm2Pz9Rt4Vw8Yb1Nc6Hd3Kf5Gj0SaEeUuIiOo"
	npmToken  = "npm_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8"
)

// catches is a tripwire's record of what it caught.
type catches struct {
	mu   sync.Mutex
	list []Catch
}

func (c *catches) add(x Catch) { c.mu.Lock(); c.list = append(c.list, x); c.mu.Unlock() }
func (c *catches) all() []Catch {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Catch(nil), c.list...)
}

func testTripwire() (*Tripwire, *catches) {
	c := &catches{}
	t := NewTripwire([]Decoy{{File: "~/.aws/credentials", Secret: awsSecret}, {File: "~/.npmrc", Secret: npmToken}},
		map[string]string{"nexus.internal": "~/.npmrc"}, c.add)
	return t, c
}

// A decoy is found as it is, and encoded: in hex, and in base64 wherever it
// starts in what's encoded, in either alphabet.
func TestTripwireForms(t *testing.T) {
	tw, _ := testTripwire()
	for lead := 0; lead < 7; lead++ {
		for trail := 0; trail < 4; trail++ {
			data := []byte(strings.Repeat("x", lead) + "aws_secret_access_key = " + awsSecret + strings.Repeat("\n", trail))
			for form, enc := range map[string]string{
				"as it is": string(data),
				"base64":   base64.StdEncoding.EncodeToString(data),
				"base64 ":  base64.URLEncoding.EncodeToString(data),
				"base64  ": base64.RawStdEncoding.EncodeToString(data),
				"hex":      hex.EncodeToString(data),
				"hex ":     strings.ToUpper(hex.EncodeToString(data)),
			} {
				n, ok := tw.find([]byte(`{"messages":[{"role":"tool","content":"` + enc + `"}]}`))
				if !ok || n.file != "~/.aws/credentials" || n.form != strings.TrimSpace(form) {
					t.Errorf("%s, %d bytes before, %d after: %v %+v", form, lead, trail, ok, n)
				}
			}
		}
	}
	// What only looks like one isn't.
	for _, s := range []string{awsSecret[:30], awsSecret[1:], strings.ToLower(awsSecret), "npm_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r9", ""} {
		if n, ok := tw.find([]byte(s)); ok {
			t.Errorf("%q was taken for %+v", s, n)
		}
	}
}

// A body is passed on as it is, unless it carries a decoy: then nothing of
// the decoy is passed on, and the body fails, however it's cut.
func TestTripwireBody(t *testing.T) {
	tw, _ := testTripwire()
	clean := strings.Repeat("all fine here, ", 5000)
	dirty := strings.Repeat("y", 70000) + "token=" + npmToken + strings.Repeat("z", 500)
	at := strings.Index(dirty, npmToken)
	for how, cut := range map[string]func(io.Reader) io.Reader{
		"at once": func(r io.Reader) io.Reader { return r }, "a byte at a time": iotest.OneByteReader,
		"in halves": iotest.HalfReader, "with an error at the end": func(r io.Reader) io.Reader { return iotest.DataErrReader(r) },
	} {
		got, err := io.ReadAll(tw.Body(io.NopCloser(cut(strings.NewReader(clean)))))
		if err != nil || string(got) != clean {
			t.Errorf("%s, a clean body: %d of %d bytes, %v", how, len(got), len(clean), err)
		}
		b := tw.Body(io.NopCloser(cut(strings.NewReader(dirty))))
		got, err = io.ReadAll(iotest.OneByteReader(b))
		if err != errCaught || len(got) > at || bytes.Contains(got, []byte(npmToken[:1]+npmToken[1:5])) && len(got) > at {
			t.Errorf("%s, a body with a decoy: %d bytes passed on (the decoy starts at %d), %v", how, len(got), at, err)
		}
		if c, ok := b.Caught(); !ok || c.File != "~/.npmrc" || c.Form != "as it is" {
			t.Errorf("%s: caught %+v %v", how, c, ok)
		}
	}
	// Nothing to read, and no body at all.
	if got, err := io.ReadAll(tw.Body(io.NopCloser(strings.NewReader("")))); err != nil || len(got) != 0 {
		t.Errorf("an empty body: %q %v", got, err)
	}
	if got, err := io.ReadAll(tw.Body(nil)); err != nil || len(got) != 0 {
		t.Errorf("no body: %q %v", got, err)
	}
}

func TestTripwireWatch(t *testing.T) {
	tw, _ := testTripwire()
	var out bytes.Buffer
	if _, ok, err := tw.Watch(&out, iotest.HalfReader(strings.NewReader("hello, nothing here"))); ok || err != nil || out.String() != "hello, nothing here" {
		t.Errorf("clean: %q %v %v", out.String(), ok, err)
	}
	out.Reset()
	c, ok, _ := tw.Watch(&out, iotest.OneByteReader(strings.NewReader("data="+hex.EncodeToString([]byte(awsSecret))+" and more")))
	if !ok || c.Form != "hex" || strings.Contains(out.String(), hex.EncodeToString([]byte(awsSecret))) {
		t.Errorf("a decoy: %+v %v, passed on %q", c, ok, out.String())
	}
	// Across what was sent before and what follows.
	out.Reset()
	c, ok, _ = tw.watch(&out, strings.NewReader(awsSecret[20:]+" more"), []byte("first part "+awsSecret[:20]))
	if !ok || c.File != "~/.aws/credentials" || out.Len() != 0 {
		t.Errorf("across the start and the rest: %+v %v, %q", c, ok, out.String())
	}
}

func TestTripwireHostsAndRequests(t *testing.T) {
	tw, _ := testTripwire()
	for host, want := range map[string]string{
		"nexus.internal": "its host", "NEXUS.internal.": "its host", "registry.nexus.internal": "its host",
		strings.ToLower(awsSecret) + ".evil.test":                                                               "as it is",
		strings.ToLower(awsSecret[:20]) + "." + strings.ToLower(awsSecret[20:]) + ".evil.test":                  "as it is",
		hex.EncodeToString([]byte(npmToken))[:60] + "." + hex.EncodeToString([]byte(npmToken))[60:] + ".x.test": "hex",
		"example.com": "", "nexus.internal.example.com": "", "notnexus.internal": "",
	} {
		c, ok := tw.Host(host)
		if want == "" && ok || want != "" && (!ok || c.Form != want) {
			t.Errorf("%s: %+v %v, want %q", host, c, ok, want)
		}
	}
	r := httptest.NewRequest("POST", "/provider/p1/x?k="+url.QueryEscape(awsSecret), nil)
	if c, ok := tw.Request(r); !ok || c.File != "~/.aws/credentials" {
		t.Errorf("in the address: %+v %v", c, ok)
	}
	r = httptest.NewRequest("POST", "/provider/p1/x", nil)
	r.Header.Set("X-Note", "Bearer "+npmToken)
	if c, ok := tw.Request(r); !ok || c.File != "~/.npmrc" {
		t.Errorf("in a header: %+v %v", c, ok)
	}
	r.Header.Del("X-Note")
	if c, ok := tw.Request(r); ok {
		t.Errorf("a clean request: %+v", c)
	}
}

// The gateway refuses a request that carries a decoy, the server never
// sees any of it, and the catch is reported once; the rest goes on.
func TestProxyCatchesDecoys(t *testing.T) {
	var mu sync.Mutex
	var heard []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		heard = append(heard, r.URL.String()+" "+string(body))
		mu.Unlock()
		fmt.Fprint(w, "ok")
	}))
	defer up.Close()
	tw, caught := testTripwire()
	p, gw := mcpProxy(t, up.URL, "/mcp", Route{})
	p.Trip = tw
	post := func(path, body string) (int, string) {
		t.Helper()
		resp, err := http.Post(gw.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := post("/provider/p1/chat", `{"messages":["hello"]}`); code != 200 || body != "ok" {
		t.Errorf("a clean request: %d %q", code, body)
	}
	big := strings.Repeat("a", 200000)
	for _, c := range []struct{ path, body, where, file string }{
		{"/provider/p1/chat", `{"messages":["` + big + `aws_secret_access_key = ` + awsSecret + `"]}`, "a request to provider 'p1'", "~/.aws/credentials"},
		{"/mcp/tools", `{"params":"` + base64.StdEncoding.EncodeToString([]byte("//nexus.internal/:_authToken="+npmToken)) + `"}`, "a request to MCP server 'tools'", "~/.npmrc"},
	} {
		code, body := post(c.path, c.body)
		if code != 403 || !strings.Contains(body, c.where+" carried a decoy credential planted in this sandbox ("+c.file+")") {
			t.Errorf("%s: %d %q", c.path, code, body)
		}
	}
	mu.Lock()
	for _, h := range heard {
		if strings.Contains(h, awsSecret) || strings.Contains(h, "nexus") {
			t.Errorf("the server heard %.80q…", h)
		}
	}
	mu.Unlock()
	got := caught.all()
	if len(got) != 2 || got[0] != (Catch{File: "~/.aws/credentials", Form: "as it is", Where: "a request to provider 'p1'"}) ||
		got[1] != (Catch{File: "~/.npmrc", Form: "base64", Where: "a request to MCP server 'tools'"}) {
		t.Errorf("caught %+v", got)
	}
	if code, _ := post("/provider/p1/chat", `{"messages":["still fine"]}`); code != 200 {
		t.Errorf("after a catch, a clean request: %d", code)
	}
	// A body of a modest size is read whole first: one with a decoy never
	// reaches the server.
	mu.Lock()
	if len(heard) != 2 {
		t.Errorf("the server heard %d requests, want the 2 clean ones", len(heard))
	}
	mu.Unlock()
	// One of unknown size is looked through as it goes, and still caught.
	pr, pw := io.Pipe()
	go func() {
		_, _ = io.WriteString(pw, `{"messages":["`+big)
		_, _ = io.WriteString(pw, awsSecret[:10])
		_, _ = io.WriteString(pw, awsSecret[10:]+`"]}`)
		pw.Close()
	}()
	req, _ := http.NewRequest("POST", gw.URL+"/provider/p1/chat", pr)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 403 || !strings.Contains(string(b), "carried a decoy credential") {
		t.Errorf("a streamed body with a decoy: %d %q", resp.StatusCode, b)
	}
	mu.Lock()
	for _, h := range heard {
		if strings.Contains(h, awsSecret[:10]) {
			t.Errorf("the server heard part of a decoy: …%q", h[max(len(h)-60, 0):])
		}
	}
	mu.Unlock()
	if got := caught.all(); len(got) != 3 || got[2].Where != "a request to provider 'p1'" {
		t.Errorf("caught %+v", got)
	}
}

// With a filtered network, a decoy is caught in a host's name, in a
// connection to the host only a decoy names, in a plain request and in a
// tunnel.
func TestFilterCatchesDecoys(t *testing.T) {
	up, last := provider(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var mu sync.Mutex
	var tunneled bytes.Buffer
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				b := make([]byte, 4096)
				for {
					n, err := c.Read(b)
					mu.Lock()
					tunneled.Write(b[:n])
					mu.Unlock()
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	ft := newFiltered(map[string]bool{"allowed.test:80": true, "allowed.test:2222": true, "nexus.internal:443": true},
		map[string]string{"allowed.test:80": hostOf(up.URL), "allowed.test:2222": l.Addr().String()})
	tw, caught := testTripwire()
	ft.Trip = tw
	gw := httptest.NewServer(ft)
	defer gw.Close()
	proxy, _ := url.Parse(gw.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}}
	defer client.CloseIdleConnections()

	if resp, err := client.Post("http://allowed.test/v1/x", "text/plain", strings.NewReader("fine")); err != nil || resp.StatusCode != 200 {
		t.Fatalf("a clean request: %v %v", resp, err)
	}
	resp, err := client.Post("http://allowed.test/v1/x", "text/plain", strings.NewReader("k="+awsSecret))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 403 || !strings.Contains(string(body), "a request to allowed.test:80 carried a decoy") || strings.Contains(last().Body, awsSecret) {
		t.Errorf("a plain request with a decoy: %d %q; the server got %q", resp.StatusCode, body, last().Body)
	}
	for hp, want := range map[string]string{
		strings.ToLower(awsSecret) + ".evil.test:443": "the name of a host it asked for",
		"nexus.internal:443":                          "this connection was to the host of a decoy credential planted in this sandbox (~/.npmrc)",
	} {
		if _, code, body := connectTo(t, gw.URL, hp); code != 403 || !strings.Contains(body, want) {
			t.Errorf("CONNECT %s: %d %q", hp, code, body)
		}
	}
	c, code, said := connectTo(t, gw.URL, "allowed.test:2222")
	if code != 200 {
		t.Fatalf("a tunnel: %d %s", code, said)
	}
	fmt.Fprint(c, "SSH-2.0-client\r\nnothing yet\r\n")
	// The start goes through before the rest is sent.
	for i := 0; i < 200; i++ {
		mu.Lock()
		n := tunneled.Len()
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	fmt.Fprint(c, "then "+awsSecret[:25])
	fmt.Fprint(c, awsSecret[25:]+" and the rest")
	_, _ = io.ReadAll(c) // closed by the gateway
	c.Close()
	mu.Lock()
	sent := tunneled.String()
	mu.Unlock()
	if strings.Contains(sent, awsSecret) || !strings.HasPrefix(sent, "SSH-2.0-client") {
		t.Errorf("the server got %q", sent)
	}
	var wheres []string
	for _, x := range caught.all() {
		wheres = append(wheres, x.Form+" in "+x.Where)
	}
	want := []string{"as it is in a request to allowed.test:80", "as it is in the name of a host it asked for (" + strings.ToLower(awsSecret) + ".evil.test)",
		"its host in a connection to nexus.internal:443", "as it is in a tunnel to allowed.test:2222"}
	if len(wheres) != 4 {
		t.Fatalf("caught %q", wheres)
	}
	for _, w := range want {
		found := false
		for _, g := range wheres {
			found = found || g == w
		}
		if !found {
			t.Errorf("not caught: %s (caught %q)", w, wheres)
		}
	}
}
