package proxy

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"paepcke.de/goproxy/internal/stats"
)

// runStats starts the stats collector with fast intervals and returns a stop
// func. Events only reach Snapshot().Events once the collector drains the
// channel, so request tests that inspect the feed must run it.
func runStats(t *testing.T, s *stats.Stats) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(done)
	}()
	return func() {
		cancel()
		<-done
	}
}

// findEvent reports whether the stats feed holds an event matching result and,
// when wantStatus is non-zero, status.
func findEvent(e *testEnv, result string, wantStatus int) bool {
	for _, ev := range e.stats.Snapshot().Events {
		if ev.Result != result {
			continue
		}
		if wantStatus != 0 && ev.Status != wantStatus {
			continue
		}
		return true
	}
	return false
}

// TestClientRequests_EventCategorization drives every kind of client request a
// go build makes and asserts each lands in the right dashboard category. Only
// genuine proxy faults (5xx, tampering, bad requests) may show up as "error";
// a version the upstream does not have (404/410) is routine traversal and must
// be recorded as a neutral "upstream" event, not an error.
func TestClientRequests_EventCategorization(t *testing.T) {
	e := newTestEnv(t, nil)
	stop := runStats(t, e.stats)
	defer stop()

	tests := []struct {
		name       string
		path       string
		wantResult string
		wantStatus int
	}{
		{"info miss", "/" + testMod + "/@v/" + testVer + ".info", "miss", 0},
		{"mod miss", "/" + testMod + "/@v/" + testVer + ".mod", "miss", 0},
		{"zip miss", "/" + testMod + "/@v/" + testVer + ".zip", "miss", 0},
		{"mod now hit", "/" + testMod + "/@v/" + testVer + ".mod", "hit", 0},
		{"info now hit", "/" + testMod + "/@v/" + testVer + ".info", "hit", 0},
		{"list passthrough", "/" + testMod + "/@v/list", "pass", 0},
		{"latest passthrough", "/" + testMod + "/@latest", "pass", 0},
		{"missing version is traversal", "/" + testMod + "/@v/v9.9.9.mod", "upstream", http.StatusNotFound},
		{"bad kind is a real error", "/" + testMod + "/@v/" + testVer + ".exe", "error", 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e.get(t, tc.path)
			deadline := time.Now().Add(3 * time.Second)
			for !findEvent(e, tc.wantResult, tc.wantStatus) {
				if time.Now().After(deadline) {
					t.Fatalf("no %q event (status %d) in feed; events=%+v",
						tc.wantResult, tc.wantStatus, e.stats.Snapshot().Events)
				}
				time.Sleep(2 * time.Millisecond)
			}
		})
	}
}

// TestClientRequests_Upstream5xxIsError proves a real upstream fault is still
// surfaced as an error, so the traversal re-categorization did not mask
// genuine failures.
func TestClientRequests_Upstream5xxIsError(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(upstream.Close)

	e := newTestEnv(t, nil)
	stop := runStats(t, e.stats)
	defer stop()
	// Point the proxy at the failing upstream (newTestEnv's sumdb is fine: the
	// request fails before verification).
	p, err := New(e.store, e.sumdbDB, e.stats, upstream.URL, nil, false, upstream.Client(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	p.ServeModule(rec, httptest.NewRequest(http.MethodGet, "/"+testMod+"/@v/"+testVer+".mod", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	deadline := time.Now().Add(3 * time.Second)
	for !findEvent(e, "error", 0) {
		if time.Now().After(deadline) {
			t.Fatalf("no error event in feed; events=%+v", e.stats.Snapshot().Events)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestClientRequests_HeadAndMethodGuard covers HEAD (allowed) and a non-GET
// method (rejected) as a client might send them.
func TestClientRequests_HeadAndMethodGuard(t *testing.T) {
	e := newTestEnv(t, nil)

	e.get(t, "/"+testMod+"/@v/"+testVer+".mod") // populate the cache
	req := httptest.NewRequest(http.MethodHead, "/"+testMod+"/@v/"+testVer+".mod", nil)
	rec := httptest.NewRecorder()
	e.proxy.ServeModule(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("HEAD status = %d, want 200", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/"+testMod+"/@v/"+testVer+".mod", nil)
	rec = httptest.NewRecorder()
	e.proxy.ServeModule(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", rec.Code)
	}
}
