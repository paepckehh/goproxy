// Package proxy implements the GOPROXY module protocol endpoints:
//
//	GET /<module>/@v/list                  forwarded upstream
//	GET /<module>/@latest                  forwarded upstream
//	GET /<module>/@v/<version>.info        cached, JSON-validated
//	GET /<module>/@v/<version>.mod         cached, hash-verified
//	GET /<module>/@v/<version>.zip         cached, hash-verified
//	GET /sumdb/<database>/...              transparently forwarded
//
// Cache misses are deduplicated with singleflight, fetched from a
// neighbouring cache when one is configured (they are queried in parallel
// before the upstream), downloaded to a temp file, verified against the
// signed checksum database record, then committed to the cache with an
// atomic rename.
package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/module"
	"golang.org/x/sync/singleflight"

	"paepcke.de/goproxy/internal/stats"
	"paepcke.de/goproxy/internal/store"
	"paepcke.de/goproxy/internal/sumdb"
)

const (
	negTTL       = time.Minute
	smallBodyMax = 4 << 20 // .info and .mod bodies must stay small

	// fetchTimeout bounds one shared download. The fetch is detached from
	// the requesting client's context, so without a deadline a stalled
	// upstream body would hang the fetch (and every waiter) forever.
	fetchTimeout = 30 * time.Minute

	// neighbourHeaderTimeout bounds how long a neighbour cache may take to
	// answer before the upstream fallback proceeds. It covers the response
	// header only, so large zip bodies stream without a deadline.
	neighbourHeaderTimeout = 5 * time.Second
)

// statusError passes an upstream status code through to the client.
type statusError struct {
	code int
	body string
}

func (e *statusError) Error() string { return fmt.Sprintf("upstream status %d", e.code) }

// verifyError reports failed checksum verification; content is refused.
type verifyError struct{ detail string }

func (e *verifyError) Error() string { return e.detail }

// fetchResult is what a completed download looks like.
type fetchResult struct {
	file      *store.File
	bytesUp   int64
	verified  bool
	fromCache bool
	neighbour string // neighbour cache that served it; empty for upstream
}

// Proxy serves the module protocol against a cache and an upstream.
type Proxy struct {
	store    *store.Store
	sumdb    *sumdb.DB
	stats    *stats.Stats
	upstream *url.URL
	verify   bool
	client   *http.Client
	log      *slog.Logger

	// neighbours are other goproxy instances asked, in parallel, before
	// the upstream on a cache miss.
	neighbours      []*url.URL
	neighbourClient *http.Client

	inflight singleflight.Group

	negMu sync.Mutex
	neg   map[string]negEntry // upstream 404/410 negative cache, per request key

	sumdbProxy http.Handler
}

// New creates the proxy. upstream is e.g. https://proxy.golang.org.
// neighbours are base URLs of other goproxy instances (e.g.
// http://goproxy1:9090) asked in parallel before the upstream on a cache
// miss; invalid entries reject the configuration instead of silently
// disabling the feature.
func New(st *store.Store, db *sumdb.DB, m *stats.Stats, upstream string, neighbours []string, verify bool, client *http.Client, log *slog.Logger) (*Proxy, error) {
	u, err := url.Parse(upstream)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("proxy: invalid upstream url %q", upstream)
	}
	nbs, err := parseNeighbours(neighbours)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = &http.Client{}
	}
	if log == nil {
		log = slog.Default()
	}
	// SetURL rewrites the outbound Host header too: sum.golang.org rejects
	// requests that still carry the proxy's own Host.
	base := db.Base()
	rp := &httputil.ReverseProxy{
		Rewrite:   func(r *httputil.ProxyRequest) { r.SetURL(base) },
		Transport: client.Transport,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// Per-request noise: only operators running with DEBUG=1 see it.
			log.Debug("proxy: checksum database unreachable",
				"database", base.Host, "path", r.URL.Path, "err", err)
			w.WriteHeader(http.StatusBadGateway)
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode != http.StatusOK {
				// A 404 here is routine (module not in the database).
				log.Debug("proxy: checksum database refused request",
					"database", base.Host, "path", resp.Request.URL.Path, "status", resp.StatusCode)
			}
			return nil
		},
	}
	return &Proxy{
		store:           st,
		sumdb:           db,
		stats:           m,
		upstream:        u,
		verify:          verify,
		client:          client,
		log:             log,
		neighbours:      nbs,
		neighbourClient: neighbourClient(client),
		neg:             make(map[string]negEntry),
		sumdbProxy:      rp,
	}, nil
}

// ServeSumDB forwards checksum database requests, so go clients can run
// their own full verification through this proxy. The go protocol is
// GET <proxy>/sumdb/<db>/<path>: the <path> is forwarded verbatim to the
// configured database, so <db> must be its name. The name may contain a
// slash (host/path), so match the whole name rather than one path element.
func (p *Proxy) ServeSumDB(w http.ResponseWriter, r *http.Request) {
	name := p.sumdb.Name()
	rest, ok := strings.CutPrefix(r.URL.Path, "/sumdb/")
	prefix := name + "/"
	if !ok || !strings.HasPrefix(rest, prefix) {
		http.NotFound(w, r)
		return
	}
	path := strings.TrimPrefix(strings.TrimPrefix(rest, prefix), "/")
	if path == "" {
		http.NotFound(w, r)
		return
	}
	// The go client probes this endpoint before using the proxy for
	// checksum-database traffic. Forwarding the probe upstream gets a
	// 404, after which the client bypasses the proxy and connects to
	// the database directly. Answer it locally.
	if path == "supported" {
		w.WriteHeader(http.StatusOK)
		return
	}
	start := time.Now()
	cw := &countingWriter{ResponseWriter: w}
	r.URL.Path = "/" + path
	r.URL.RawPath = ""
	p.sumdbProxy.ServeHTTP(cw, r)
	p.stats.Pass(name, "sumdb", cw.n, time.Since(start))
}

// ServeModule handles a module protocol request. The path must be the
// request path (starting with /).
func (p *Proxy) ServeModule(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/")

	if mod, ok := strings.CutSuffix(rest, "/@latest"); ok && mod != "" {
		p.passThrough(w, r, mod, "@latest", start)
		return
	}
	mod, tail, ok := strings.Cut(rest, "/@v/")
	if !ok || mod == "" {
		p.badRequest(w, mod, "invalid module request path")
		return
	}
	if tail == "list" {
		p.passThrough(w, r, mod, "@v/list", start)
		return
	}

	dot := strings.LastIndexByte(tail, '.')
	if dot < 0 {
		p.badRequest(w, mod, "missing file kind")
		return
	}
	verEsc, kind := tail[:dot], tail[dot+1:]
	if kind != string(store.KindInfo) && kind != string(store.KindMod) && kind != string(store.KindZip) {
		p.badRequest(w, mod, "unknown file kind "+kind)
		return
	}
	modPath, err := module.UnescapePath(mod)
	if err != nil {
		p.badRequest(w, mod, "invalid escaped module path")
		return
	}
	if err := module.CheckPath(modPath); err != nil {
		p.badRequest(w, modPath, "invalid module path")
		return
	}
	ver, err := module.UnescapeVersion(verEsc)
	if err != nil {
		p.badRequest(w, modPath, "invalid version "+verEsc)
		return
	}
	// A canonical version (v1.2.3, a pseudo-version, +incompatible) is
	// immutable and cacheable. Anything else is a version query: branches,
	// short tags like v1.2, commit hashes. The go command asks for those as
	// <module>/@v/<query>.info and reads the canonical version from the
	// answer, so only the upstream can resolve them and the answer moves.
	if ver == "" || module.CanonicalVersion(ver) != ver {
		if store.Kind(kind) != store.KindInfo || !validQuery(ver) {
			p.badRequest(w, modPath, "invalid version "+verEsc)
			return
		}
		p.passThrough(w, r, mod, "@v/"+verEsc+".info", start)
		return
	}

	p.serveVersioned(w, r, modPath, ver, store.Kind(kind), start)
}

// validQuery reports whether a non-canonical version query (branch name,
// short tag, commit hash) can be forwarded as one upstream path element.
// module.EscapeVersion already rejects slashes and dot segments, so a query
// can never climb out of the module's @v/ directory; this guards the raw
// characters a hand-written request could still smuggle in.
func validQuery(q string) bool {
	if q == "" || q == "." || q == ".." {
		return false
	}
	for _, r := range q {
		if r <= ' ' || r == 0x7f || r == '/' || r == '\\' || r == '%' || r == '?' || r == '#' {
			return false
		}
	}
	return true
}

func (p *Proxy) badRequest(w http.ResponseWriter, mod, detail string) {
	p.stats.Error(mod, "request", detail)
	http.Error(w, "goproxy: "+detail, http.StatusBadRequest)
}

// serveVersioned serves a versioned, immutable module file.
func (p *Proxy) serveVersioned(w http.ResponseWriter, r *http.Request, mod, ver string, kind store.Kind, start time.Time) {
	if f, err := p.store.Open(mod, ver, kind); err == nil {
		p.serveFile(w, r, f, mod, ver, kind, start, true)
		return
	}

	key := mod + "@" + ver + ":" + string(kind)
	// The shared download runs detached from this request's context: one
	// client walking away must not abort the fetch every waiter shares,
	// and a completed fetch still warms the cache. The timeout keeps a
	// stalled upstream from pinning the fetch (and its waiters) forever.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), fetchTimeout)
	defer cancel()
	fetched := false
	v, err, _ := p.inflight.Do(key, func() (any, error) {
		fetched = true
		return p.fetch(ctx, mod, ver, kind)
	})
	if err != nil {
		p.serveFetchError(w, err, mod, ver, kind, start)
		return
	}
	res := v.(*fetchResult)
	if res.fromCache || !fetched {
		// This request queued on a concurrent fetch (or the cache was
		// populated while we queued): serve it as a hit. The fetcher
		// itself accounts the miss below.
		p.serveFile(w, r, res.file, mod, ver, kind, start, true)
		return
	}
	served := p.serveFile(w, r, res.file, mod, ver, kind, start, false)
	if res.neighbour != "" {
		p.stats.NeighbourHit(mod, ver, string(kind), res.bytesUp, served, time.Since(start), res.verified, res.neighbour)
		return
	}
	p.stats.Miss(mod, ver, string(kind), res.bytesUp, served, time.Since(start), res.verified)
}

// serveFile streams a cached file and accounts the hit (or the served half
// of a miss). It returns the number of bytes served.
func (p *Proxy) serveFile(w http.ResponseWriter, r *http.Request, f *store.File, mod, ver string, kind store.Kind, start time.Time, wasHit bool) int64 {
	file, err := f.Open()
	if err != nil {
		p.stats.Error(mod, string(kind), "open cached file: "+err.Error())
		http.Error(w, "goproxy: cache file missing", http.StatusInternalServerError)
		return 0
	}
	defer file.Close()

	w.Header().Set("Content-Type", contentType(kind))
	w.Header().Set("Cache-Control", "public, max-age=86400, immutable")

	cw := &countingWriter{ResponseWriter: w}
	http.ServeContent(cw, r, f.Path, f.FetchedAt, file)

	n := cw.n
	f.RecordHit(n)
	if wasHit {
		p.stats.Hit(mod, ver, string(kind), n, time.Since(start))
	}
	return n
}

func contentType(kind store.Kind) string {
	switch kind {
	case store.KindInfo:
		return "application/json"
	case store.KindMod:
		return "text/plain; charset=utf-8"
	default:
		return "application/zip"
	}
}

// fetch downloads, verifies and caches a module file.
func (p *Proxy) fetch(ctx context.Context, mod, ver string, kind store.Kind) (*fetchResult, error) {
	if f, err := p.store.Open(mod, ver, kind); err == nil {
		return &fetchResult{file: f, fromCache: true, verified: f.Verified}, nil
	}
	if code := p.negative(mod, ver, kind); code != 0 {
		return nil, &statusError{code: code, body: "upstream previously reported " + http.StatusText(code)}
	}

	esc, err := module.EscapePath(mod)
	if err != nil {
		return nil, &statusError{code: http.StatusBadRequest, body: err.Error()}
	}
	escv, err := module.EscapeVersion(ver)
	if err != nil {
		return nil, &statusError{code: http.StatusBadRequest, body: err.Error()}
	}
	segments := []string{esc, "@v", escv + "." + string(kind)}

	// Neighbour caches first: a warm neighbour saves the slow, metered
	// upstream fetch. They are all asked in parallel; the first copy wins
	// and cancels the rest. Only a full neighbour miss reaches upstream.
	resp, neighbour := p.fromNeighbours(ctx, segments)
	if resp == nil {
		if len(p.neighbours) > 0 {
			p.stats.NeighbourMiss()
		}
		u := p.upstream.JoinPath(segments...)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("proxy: %w", err)
		}
		resp, err = p.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("proxy: fetch %s@%s: %w", mod, ver, err)
		}
		if resp.StatusCode != http.StatusOK {
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
				p.setNegative(mod, ver, kind, resp.StatusCode)
			}
			return nil, &statusError{
				code: resp.StatusCode,
				body: fmt.Sprintf("upstream %s: %s", u.Host, statusSummary(resp.Body)),
			}
		}
	}
	defer resp.Body.Close()

	// The signed checksum record for this version, when one exists.
	var rec *sumdb.Record
	if p.verify && kind != store.KindInfo {
		rec, err = p.sumdb.Lookup(mod, ver)
		if errors.Is(err, sumdb.ErrUnknown) {
			// Private or brand-new module: no record, serve unverified.
			rec = nil
			p.log.Debug("proxy: no checksum record, serving unverified",
				"module", mod, "version", ver)
		} else if err != nil {
			return nil, fmt.Errorf("proxy: checksum db lookup %s@%s: %w", mod, ver, err)
		}
	}

	var res *fetchResult
	switch kind {
	case store.KindZip:
		res, err = p.fetchZip(resp.Body, mod, ver, rec)
	case store.KindMod:
		res, err = p.fetchMod(resp.Body, mod, ver, rec)
	default:
		res, err = p.fetchInfo(resp.Body, mod, ver)
	}
	if res != nil {
		res.neighbour = neighbour
	}
	return res, err
}

// parseNeighbours validates the neighbour cache base URLs.
func parseNeighbours(raw []string) ([]*url.URL, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]*url.URL, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, s := range raw {
		u, err := url.Parse(s)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("proxy: invalid neighbour url %q", s)
		}
		key := strings.TrimRight(u.String(), "/")
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, u)
	}
	return out, nil
}

// neighbourClient derives a client for neighbour lookups from the module
// client: same pool and dial timeouts, but a short response-header
// timeout, so one unresponsive neighbour cannot stall the upstream
// fallback. Bodies stream without a deadline (a zip may be large).
func neighbourClient(base *http.Client) *http.Client {
	c := *base
	var tr *http.Transport
	switch t := base.Transport.(type) {
	case *http.Transport:
		tr = t
	case nil:
		def, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return &c
		}
		tr = def
	default:
		return &c // custom round tripper: reuse as-is
	}
	clone := tr.Clone()
	if clone.ResponseHeaderTimeout == 0 || clone.ResponseHeaderTimeout > neighbourHeaderTimeout {
		clone.ResponseHeaderTimeout = neighbourHeaderTimeout
	}
	c.Transport = clone
	return &c
}

// fromNeighbours asks every configured neighbour cache for the file in
// parallel and returns the first successful response. A nil response means
// no neighbour has it (or none is configured); the caller then falls back
// to the configured upstream. The returned body owns the lookup group:
// closing it aborts the still-pending neighbours, and their late replies
// are drained and closed.
func (p *Proxy) fromNeighbours(ctx context.Context, segments []string) (*http.Response, string) {
	if len(p.neighbours) == 0 {
		return nil, ""
	}
	ctx, cancel := context.WithCancel(ctx)
	type reply struct {
		resp *http.Response
		from string
	}
	replies := make(chan reply, len(p.neighbours))
	for _, nb := range p.neighbours {
		u := nb.JoinPath(segments...)
		go func(u *url.URL) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
			if err != nil {
				p.log.Debug("proxy: neighbour request", "url", u.Redacted(), "err", err)
				replies <- reply{}
				return
			}
			resp, err := p.neighbourClient.Do(req)
			if err != nil {
				p.log.Debug("proxy: neighbour unreachable",
					"neighbour", u.Host, "path", u.Path, "err", err)
				replies <- reply{}
				return
			}
			if resp.StatusCode != http.StatusOK {
				resp.Body.Close()
				p.log.Debug("proxy: neighbour has no copy",
					"neighbour", u.Host, "path", u.Path, "status", resp.StatusCode)
				replies <- reply{}
				return
			}
			replies <- reply{resp: resp, from: u.Host}
		}(u)
	}
	// A winning body cancels the group on Close, so the lookups that lose
	// the race can still deliver a reply: drain and close them.
	drain := func(n int) {
		if n == 0 {
			return
		}
		go func() {
			for range n {
				if r := <-replies; r.resp != nil {
					r.resp.Body.Close()
				}
			}
		}()
	}
	for i := range p.neighbours {
		r := <-replies
		if r.resp != nil {
			r.resp.Body = &cancelBody{ReadCloser: r.resp.Body, cancel: cancel}
			drain(len(p.neighbours) - i - 1)
			return r.resp, r.from
		}
	}
	cancel()
	return nil, ""
}

// cancelBody cancels the neighbour lookup group once the winning response
// body is closed, aborting the requests that lost the race.
type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

func (p *Proxy) fetchZip(body io.Reader, mod, ver string, rec *sumdb.Record) (*fetchResult, error) {
	tmp, err := p.store.Create()
	if err != nil {
		return nil, fmt.Errorf("proxy: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath) // no-op after a successful commit
	size, err := io.Copy(tmp, body)
	serr := tmp.Sync() // the rename below must not outrun the data
	cerr := tmp.Close()
	if err != nil || serr != nil || cerr != nil {
		return nil, errors.Join(err, serr, cerr)
	}

	hash, err := sumdb.HashZip(tmpPath)
	if err != nil {
		return nil, fmt.Errorf("proxy: hash %s@%s: %w", mod, ver, err)
	}
	// A record without a zip line (custom databases) does not verify this
	// kind; only a present hash that disagrees is tampering.
	verified := rec != nil && rec.ZipHash != ""
	if verified && strings.TrimPrefix(hash, "h1:") != rec.ZipHash {
		return nil, &verifyError{detail: fmt.Sprintf("zip hash mismatch for %s@%s: got %s, want h1:%s", mod, ver, hash, rec.ZipHash)}
	}
	f, err := p.store.Put(mod, ver, store.KindZip, tmpPath, hash, verified)
	if err != nil {
		return nil, fmt.Errorf("proxy: %w", err)
	}
	if rec != nil {
		p.putRecord(mod, ver, rec)
	}
	return &fetchResult{file: f, bytesUp: size, verified: verified}, nil
}

func (p *Proxy) fetchMod(body io.Reader, mod, ver string, rec *sumdb.Record) (*fetchResult, error) {
	data, err := io.ReadAll(io.LimitReader(body, smallBodyMax+1))
	if err != nil {
		return nil, fmt.Errorf("proxy: read %s@%s: %w", mod, ver, err)
	}
	if len(data) > smallBodyMax {
		return nil, fmt.Errorf("proxy: %s@%s: go.mod exceeds %d bytes", mod, ver, smallBodyMax)
	}
	hash, err := sumdb.HashMod(data)
	if err != nil {
		return nil, fmt.Errorf("proxy: hash %s@%s: %w", mod, ver, err)
	}
	// A record without a go.mod line (custom databases) does not verify
	// this kind; only a present hash that disagrees is tampering.
	verified := rec != nil && rec.ModHash != ""
	if verified && strings.TrimPrefix(hash, "h1:") != rec.ModHash {
		return nil, &verifyError{detail: fmt.Sprintf("go.mod hash mismatch for %s@%s: got %s, want h1:%s", mod, ver, hash, rec.ModHash)}
	}
	f, err := p.store.PutBytes(mod, ver, store.KindMod, data, hash, verified)
	if err != nil {
		return nil, fmt.Errorf("proxy: %w", err)
	}
	if rec != nil {
		p.putRecord(mod, ver, rec)
	}
	return &fetchResult{file: f, bytesUp: int64(len(data)), verified: verified}, nil
}

func (p *Proxy) fetchInfo(body io.Reader, mod, ver string) (*fetchResult, error) {
	data, err := io.ReadAll(io.LimitReader(body, smallBodyMax+1))
	if err != nil {
		return nil, fmt.Errorf("proxy: read %s@%s: %w", mod, ver, err)
	}
	if len(data) > smallBodyMax {
		return nil, fmt.Errorf("proxy: %s@%s: info exceeds %d bytes", mod, ver, smallBodyMax)
	}
	var probe struct {
		Version string `json:"Version"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil, fmt.Errorf("proxy: %s@%s: invalid info json: %w", mod, ver, err)
	}
	// json.Unmarshal accepts null and objects without a Version, and a
	// broken upstream could answer for another version. Cache only the
	// metadata the protocol promises for this exact request.
	if probe.Version != ver {
		return nil, fmt.Errorf("proxy: %s@%s: info version mismatch %q", mod, ver, probe.Version)
	}
	f, err := p.store.PutBytes(mod, ver, store.KindInfo, data, "", false)
	if err != nil {
		return nil, fmt.Errorf("proxy: %w", err)
	}
	return &fetchResult{file: f, bytesUp: int64(len(data))}, nil
}

func (p *Proxy) putRecord(mod, ver string, rec *sumdb.Record) {
	if err := p.store.PutRecord(mod, ver, rec.Raw); err != nil {
		p.log.Warn("proxy: storing checksum record", "module", mod, "version", ver, "err", err)
	}
}

// passThrough forwards a mutable request (list, latest) without caching.
func (p *Proxy) passThrough(w http.ResponseWriter, r *http.Request, mod, what string, start time.Time) {
	modPath, err := module.UnescapePath(mod)
	if err != nil {
		p.badRequest(w, mod, "invalid escaped module path")
		return
	}
	if err := module.CheckPath(modPath); err != nil {
		p.badRequest(w, modPath, "invalid module path")
		return
	}
	esc, err := module.EscapePath(modPath)
	if err != nil {
		p.badRequest(w, modPath, "invalid module path")
		return
	}
	u := p.upstream.JoinPath(esc, what)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, u.String(), nil)
	if err != nil {
		p.log.Debug("proxy: building upstream request",
			"module", modPath, "what", what, "url", u.String(), "err", err)
		p.stats.Error(modPath, what, err.Error())
		http.Error(w, "goproxy: bad request", http.StatusBadRequest)
		return
	}
	resp, err := p.client.Do(req)
	if err != nil {
		p.log.Debug("proxy: upstream unreachable",
			"module", modPath, "what", what, "url", u.String(),
			"took", time.Since(start).Round(time.Millisecond), "err", err)
		p.stats.Error(modPath, what, err.Error())
		http.Error(w, "goproxy: upstream unreachable: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Cache-Control", "no-store")
	if resp.StatusCode != http.StatusOK {
		head, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		p.log.Debug("proxy: upstream refused request",
			"module", modPath, "what", what, "url", u.String(), "status", resp.StatusCode,
			"took", time.Since(start).Round(time.Millisecond), "err", strings.TrimSpace(string(head)))
		w.WriteHeader(resp.StatusCode)
		w.Write(head)
		io.Copy(w, resp.Body)
		p.stats.UpstreamStatus(modPath, "", what, resp.StatusCode, time.Since(start))
		return
	}
	cw := &countingWriter{ResponseWriter: w}
	w.WriteHeader(http.StatusOK)
	io.Copy(cw, resp.Body)
	p.stats.Pass(modPath, what, cw.n, time.Since(start))
}

func (p *Proxy) serveFetchError(w http.ResponseWriter, err error, mod, ver string, kind store.Kind, start time.Time) {
	var se *statusError
	if errors.As(err, &se) {
		p.log.Debug("proxy: upstream refused module file",
			"module", mod, "version", ver, "kind", kind, "status", se.code,
			"took", time.Since(start).Round(time.Millisecond), "err", se.body)
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "goproxy: "+se.body, se.code)
		// A non-200 upstream status is not a proxy failure: a 404/410 for a
		// version the upstream does not have is normal traversal, and the
		// client asked for something that does not exist. Record it as a
		// neutral "upstream" result so the dashboard does not flag routine
		// traversal as an error; only 5xx (a real upstream fault) is an error.
		if se.code >= 500 {
			p.stats.Error(mod, string(kind), se.body)
		} else {
			p.stats.UpstreamStatus(mod, ver, string(kind), se.code, time.Since(start))
		}
		return
	}
	var ve *verifyError
	if errors.As(err, &ve) {
		p.log.Error("proxy: refused tampered module",
			"module", mod, "version", ver, "kind", kind, "err", ve.detail)
		http.Error(w, "goproxy: "+ve.detail, http.StatusBadGateway)
		p.stats.VerifyFailure(mod, ver, ve.detail)
		return
	}
	p.log.Debug("proxy: fetch failed", "module", mod, "version", ver, "kind", kind, "err", err)
	http.Error(w, "goproxy: upstream fetch failed: "+err.Error(), http.StatusBadGateway)
	p.stats.Error(mod, string(kind), err.Error())
}

func statusSummary(body io.Reader) string {
	data, err := io.ReadAll(io.LimitReader(body, 256))
	if err != nil || len(data) == 0 {
		return http.StatusText(http.StatusBadGateway)
	}
	return strings.TrimSpace(string(data))
}

type negEntry struct {
	code    int
	expires time.Time
}

// negative returns the cached negative upstream status for a key, if fresh.
func (p *Proxy) negative(mod, ver string, kind store.Kind) int {
	p.negMu.Lock()
	defer p.negMu.Unlock()
	entry, ok := p.neg[negKey(mod, ver, kind)]
	if !ok {
		return 0
	}
	if !time.Now().Before(entry.expires) {
		delete(p.neg, negKey(mod, ver, kind))
		return 0
	}
	return entry.code
}

func (p *Proxy) setNegative(mod, ver string, kind store.Kind, code int) {
	p.negMu.Lock()
	defer p.negMu.Unlock()
	// ponytail: unbounded growth guard; a full reset just refetches.
	if len(p.neg) > 10000 {
		p.neg = make(map[string]negEntry)
	}
	p.neg[negKey(mod, ver, kind)] = negEntry{code: code, expires: time.Now().Add(negTTL)}
}

func negKey(mod, ver string, kind store.Kind) string {
	return mod + "@" + ver + ":" + string(kind)
}

type countingWriter struct {
	http.ResponseWriter
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.ResponseWriter.Write(b)
	c.n += int64(n)
	return n, err
}

// ReadFrom preserves the underlying ResponseWriter's optimized copy path
// (sendfile for *os.File bodies in net/http) while still accounting bytes.
func (c *countingWriter) ReadFrom(r io.Reader) (int64, error) {
	if rf, ok := c.ResponseWriter.(io.ReaderFrom); ok {
		n, err := rf.ReadFrom(r)
		c.n += n
		return n, err
	}
	n, err := io.Copy(struct{ io.Writer }{c}, r)
	return n, err
}

// Flush and Unwrap keep optional ResponseWriter behavior available to
// streaming handlers (the sumdb reverse proxy) behind the counter.
func (c *countingWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (c *countingWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }
