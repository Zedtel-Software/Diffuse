package provider

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/Zedtel-Software/diffuse/internal/store"
)

// The apps speak each service's own API to /api/v1/connect/{provider}/…, signed in with their
// Diffuse token where the service's own token would go. The proxy swaps it for the real one on
// the way out, and back in answers, so credentials never leave the server.

// Proxied reports whether the apps reach a kind through Diffuse.
func Proxied(kind string) bool {
	return kind == store.ProviderJellyfin || kind == store.ProviderCalibre || kind == store.ProviderPinePods
}

var authToken = regexp.MustCompile(`(?i)\bToken="([^"]*)"`)

// TokenFrom finds the Diffuse token in any of the places these services take theirs.
func TokenFrom(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if m := authToken.FindStringSubmatch(h); m != nil {
		return m[1]
	}
	if t, ok := strings.CutPrefix(h, "Bearer "); ok {
		return strings.TrimSpace(t)
	}
	if _, password, ok := r.BasicAuth(); ok {
		return password
	}
	for _, name := range []string{"Api-Key", "X-Emby-Token", "X-MediaBrowser-Token", "X-Transfuse-Token"} {
		if t := r.Header.Get(name); t != "" {
			return t
		}
	}
	q := r.URL.Query()
	for _, name := range []string{"ApiKey", "api_key", "token"} {
		if t := q.Get(name); t != "" {
			return t
		}
	}
	return ""
}

// public are the pages Jellyfin itself serves to anyone: artwork and its name.
var public = regexp.MustCompile(`(?i)^/(items/[0-9a-f-]+/images/.+|users/[0-9a-f-]+/images/.+|userimage|artists/[^/]+/images/.+|system/info/public|system/ping|branding/.+)$`)

// Public reports whether a request needs no sign-in, as at the service.
func Public(p store.Provider, r *http.Request, path string) bool {
	if p.Kind != store.ProviderJellyfin || (r.Method != http.MethodGet && r.Method != http.MethodHead) || strings.Contains(path, "..") {
		return false
	}
	base, _ := url.Parse(p.URL)
	return public.MatchString(strings.TrimPrefix(path, base.Path))
}

// Proxy passes a request on. path is the path at the service, root is where the proxy is as the
// app sees it, token is the app's Diffuse token and secret what the service wants instead.
func (h *Hub) Proxy(w http.ResponseWriter, r *http.Request, p store.Provider, path, root, token, secret string) {
	base, err := url.Parse(p.URL)
	if err != nil {
		http.Error(w, "the provider's address isn't valid", http.StatusBadGateway)
		return
	}
	origin := base.Scheme + "://" + base.Host
	if p.Kind == store.ProviderCalibre {
		secret = "" // a password: it goes in the sign-in below, never in the text
	}
	swap := func(s string) string {
		if token == "" {
			return s
		}
		return strings.ReplaceAll(s, token, secret)
	}
	var transport http.RoundTripper = h.Client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	if p.Kind == store.ProviderCalibre {
		transport = &signIn{next: transport, user: p.User, password: p.Secret}
	}
	proxy := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			out := pr.Out
			out.URL.Scheme, out.URL.Host, out.Host = base.Scheme, base.Host, base.Host
			out.URL.Path, out.URL.RawPath = path, ""
			q := pr.In.URL.Query()
			q.Del("token")
			for _, values := range q {
				for i := range values {
					values[i] = swap(values[i])
				}
			}
			out.URL.RawQuery = q.Encode()
			for _, values := range out.Header {
				for i := range values {
					values[i] = swap(values[i])
				}
			}
			for _, name := range []string{"Cookie", "X-Transfuse-Token", "Origin", "Referer", "Accept-Encoding"} {
				out.Header.Del(name)
			}
			if p.Kind == store.ProviderCalibre {
				out.Header.Del("Authorization")
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			resp.Header.Del("Www-Authenticate")
			if at := resp.Header.Get("Location"); at != "" {
				switch {
				case strings.HasPrefix(at, origin+"/"):
					at = root + strings.TrimPrefix(at, origin)
				case strings.HasPrefix(at, "/") && !strings.HasPrefix(at, "//"):
					at = root + at
				}
				if secret != "" && token != "" {
					at = strings.ReplaceAll(at, secret, token)
				}
				resp.Header.Set("Location", at)
			}
			return rewriteBody(resp, origin, root, secret, token)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil && !errors.Is(err, context.Canceled) {
				h.Log.Warn("a provider didn't answer", "provider", p.Name, "err", hideAddress(err).Error())
			}
			http.Error(w, p.Name+" didn't answer", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}

const maxText = 64 << 20

var rootLink = regexp.MustCompile(`((?:href|src)=["'])/([^/])`)

// rewriteBody points links in text answers at the proxy and hides the service's token.
func rewriteBody(resp *http.Response, origin, root, secret, token string) error {
	kind := strings.ToLower(resp.Header.Get("Content-Type"))
	markup := strings.Contains(kind, "xml") || strings.Contains(kind, "html")
	if resp.Request.Method == http.MethodHead || resp.StatusCode == http.StatusPartialContent || resp.StatusCode == http.StatusSwitchingProtocols ||
		!(markup || strings.Contains(kind, "json") || strings.Contains(kind, "mpegurl")) {
		return nil
	}
	if resp.Header.Get("Content-Encoding") != "" {
		return errors.New("it compressed an answer without being asked")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxText+1))
	resp.Body.Close()
	if err != nil {
		return err
	}
	if len(raw) > maxText {
		return errors.New("its answer is too long")
	}
	if secret != "" {
		raw = bytes.ReplaceAll(raw, []byte(secret), []byte(token))
	}
	raw = bytes.ReplaceAll(raw, []byte(origin+"/"), []byte(root+"/"))
	if markup {
		raw = rootLink.ReplaceAll(raw, []byte("${1}"+root+"/${2}"))
	}
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	resp.ContentLength = int64(len(raw))
	resp.Header.Set("Content-Length", strconv.Itoa(len(raw)))
	return nil
}

// MARK: Calibre's sign-in

func (h *Hub) calibre(ctx context.Context, p store.Provider, address string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	transport := h.Client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	resp, err := (&http.Client{Transport: &signIn{next: transport, user: p.User, password: p.Secret}}).Do(req)
	if err != nil {
		return nil, hideAddress(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, ErrSignIn
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("it answered %s", resp.Status)
	}
	if !bytes.Contains(raw, []byte("<feed")) {
		return nil, errors.New("that address isn't an OPDS catalog (Calibre's ends in /opds)")
	}
	return raw, nil
}

// signIn answers Basic and Digest challenges; Calibre's content server uses either.
type signIn struct {
	next           http.RoundTripper
	user, password string
}

func (s *signIn) RoundTrip(req *http.Request) (*http.Response, error) {
	if s.user == "" {
		return s.next.RoundTrip(req)
	}
	resp, err := s.next.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || (req.Body != nil && req.Body != http.NoBody) {
		return resp, err
	}
	again := req.Clone(req.Context())
	for _, c := range resp.Header.Values("Www-Authenticate") {
		if strings.HasPrefix(strings.ToLower(c), "digest ") {
			if v := digest(c[7:], s.user, s.password, req.Method, req.URL.RequestURI()); v != "" {
				again.Header.Set("Authorization", v)
			}
			break
		}
		if strings.HasPrefix(strings.ToLower(c), "basic") {
			again.SetBasicAuth(s.user, s.password)
		}
	}
	if again.Header.Get("Authorization") == "" {
		return resp, nil
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	return s.next.RoundTrip(again)
}

var digestPart = regexp.MustCompile(`(\w+)=(?:"([^"]*)"|([^\s,]+))`)

// digest answers a challenge (RFC 7616: MD5 or SHA-256, with or without qop=auth).
func digest(challenge, user, password, method, uri string) string {
	c := map[string]string{}
	for _, m := range digestPart.FindAllStringSubmatch(challenge, -1) {
		c[strings.ToLower(m[1])] = m[2] + m[3]
	}
	var make func() hash.Hash
	switch strings.ToUpper(c["algorithm"]) {
	case "", "MD5":
		make = md5.New
	case "SHA-256":
		make = sha256.New
	default:
		return ""
	}
	sum := func(s string) string {
		x := make()
		_, _ = io.WriteString(x, s)
		return hex.EncodeToString(x.Sum(nil))
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	cnonce, nc := hex.EncodeToString(b[:]), "00000001"
	a1, a2 := sum(user+":"+c["realm"]+":"+password), sum(method+":"+uri)
	out := fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s"`, user, c["realm"], c["nonce"], uri)
	if c["qop"] == "" {
		out += fmt.Sprintf(`, response="%s"`, sum(a1+":"+c["nonce"]+":"+a2))
	} else {
		out += fmt.Sprintf(`, qop=auth, nc=%s, cnonce="%s", response="%s"`, nc, cnonce, sum(a1+":"+c["nonce"]+":"+nc+":"+cnonce+":auth:"+a2))
	}
	if c["algorithm"] != "" {
		out += ", algorithm=" + c["algorithm"]
	}
	if c["opaque"] != "" {
		out += fmt.Sprintf(`, opaque="%s"`, c["opaque"])
	}
	return out
}
