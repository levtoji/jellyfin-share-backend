package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jellyfin-share/jellyfin-share-backend/internal/config"
)

func TestLivePath_StableAndBound(t *testing.T) {
	share := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	a := LivePath("secret", share, "item-a", "lobby1")
	if a != LivePath("secret", share, "item-a", "lobby1") {
		t.Fatal("live path must be identical for every viewer (cache key)")
	}
	for _, other := range []string{
		LivePath("secret", share, "item-b", "lobby1"),
		LivePath("secret", share, "item-a", "lobby2"),
		LivePath("other", share, "item-a", "lobby1"),
	} {
		if a == other {
			t.Fatalf("paths must differ per item, party and secret: %s", a)
		}
	}
	want := "/api/public/live/" + share.String() + "/item-a/lobby1/"
	if !strings.HasPrefix(a, want) || !strings.HasSuffix(a, "/master.m3u8") {
		t.Fatalf("unexpected layout: %s", a)
	}
}

func TestLiveSessionKey_OnePerParty(t *testing.T) {
	if liveSessionKey("s", "i", "p") != liveSessionKey("s", "i", "p") {
		t.Fatal("same party must map to one transcode")
	}
	if liveSessionKey("s", "i", "p") == liveSessionKey("s", "i", "q") {
		t.Fatal("different parties (lobbies) must not share a transcode")
	}
	if liveSessionKey("s", "i", "p") == liveSessionKey("s", "j", "p") {
		t.Fatal("different items must not share a transcode")
	}
}

func TestNormalizeParty(t *testing.T) {
	for in, want := range map[string]string{
		"":                      "",
		"  ":                    "",
		"Lobby 1":               "lobby-1",
		"Kino_Abend":            "kino_abend",
		"../../etc":             "etc",
		"Ünïcode!":              "ncode",
		"%%%":                   "",
		strings.Repeat("a", 50): strings.Repeat("a", maxPartyLen),
	} {
		if got := NormalizeParty(in); got != want {
			t.Errorf("NormalizeParty(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIsSegmentPath(t *testing.T) {
	for u, want := range map[string]bool{
		"http://jf/Videos/x/hls1/main/3.ts?a=b": true,
		"http://jf/Videos/x/hls1/main/3.m4s":    true,
		"http://jf/Videos/x/main.m3u8?x=.ts":    false,
		"http://jf/Videos/x/master.m3u8":        false,
	} {
		if got := isSegmentPath(u); got != want {
			t.Errorf("isSegmentPath(%q) = %v, want %v", u, got, want)
		}
	}
}

func TestServeLive_RejectsBadSignature(t *testing.T) {
	p := NewStreamProxy(nil, nil, &config.Config{BackendAPIKey: "secret"})
	share := uuid.New().String()
	for name, params := range map[string][3]string{
		"other item":  {"other-item", "lobby1", liveSignature("secret", share, "item-a", "lobby1")},
		"other party": {"item-a", "lobby2", liveSignature("secret", share, "item-a", "lobby1")},
		"no party":    {"item-a", "", liveSignature("secret", share, "item-a", "")},
	} {
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("shareId", share)
		rctx.URLParams.Add("itemId", params[0])
		rctx.URLParams.Add("party", params[1])
		rctx.URLParams.Add("sig", params[2])
		rctx.URLParams.Add("*", "master.m3u8")
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
		rec := httptest.NewRecorder()

		p.ServeLive(rec, req) // db is nil: must fail before touching it

		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: got %d, want 404", name, rec.Code)
		}
	}
}

func TestProxyRequest_CacheHeaders(t *testing.T) {
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "missing") {
			http.Error(w, "nope", http.StatusNotFound)
			return
		}
		w.Write([]byte("data"))
	}))
	defer jf.Close()
	p := newTestStreamProxy(jf.URL, "key")

	cases := []struct {
		path      string
		cacheable bool
		public    bool
	}{
		{"/hls1/main/1.ts", true, true},
		{"/hls1/main/1.ts", false, false},
		{"/main.m3u8", true, false},
		{"/hls1/main/missing.ts", true, false},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		p.proxyRequest(rec, httptest.NewRequest(http.MethodGet, "/", nil), jf.URL+c.path, c.cacheable)
		got := strings.HasPrefix(rec.Header().Get("Cache-Control"), "public")
		if got != c.public {
			t.Errorf("%s cacheable=%v: Cache-Control %q", c.path, c.cacheable, rec.Header().Get("Cache-Control"))
		}
	}
}
