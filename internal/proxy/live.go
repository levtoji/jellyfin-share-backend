package proxy

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// Watch-party (shared) streams
//
// A regular stream is tied to one viewer session: its URLs contain the
// session ID and Jellyfin runs a separate transcode per viewer. That suits
// the web player, where everyone seeks on their own.
//
// A watch party is opt-in via /direct/{token}?party=<name>, meant for one
// VRChat instance whose players are synced and watch the same position.
// Party streams are keyed by (share, item, party): every viewer of that
// party gets the same URLs, Jellyfin runs one transcode for all of them,
// and finished segments are marked cacheable, so a cache in front of the
// backend (the VPS) fetches each segment through the tunnel only once.
// Lobbies watching at different positions must use different party names,
// or they keep restarting the shared transcode on each other.
//
// URL layout: /api/public/live/{shareId}/{itemId}/{party}/{sig}/master.m3u8
// sig is an HMAC over all three, so the route only serves items a share
// actually handed out and cannot be pointed at other library items.

// sigLen is the number of hex characters of the HMAC kept in the URL.
const sigLen = 32

// maxPartyLen bounds the party name kept in URLs and keys.
const maxPartyLen = 32

// NormalizeParty turns a user-supplied party name into the form used in
// URLs: lowercase letters, digits, '-' and '_' only. It returns "" if
// nothing usable is left, which means "no party".
func NormalizeParty(s string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
			b.WriteRune(c)
		case c == ' ':
			b.WriteRune('-')
		}
		if b.Len() >= maxPartyLen {
			break
		}
	}
	return strings.Trim(b.String(), "-_")
}

func liveSignature(secret, shareID, itemID, party string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("live\x00" + shareID + "\x00" + itemID + "\x00" + party))
	return hex.EncodeToString(mac.Sum(nil))[:sigLen]
}

// LivePath returns the path (without host and query) of the watch-party
// playlist for itemID of the given share. party must be normalized.
func LivePath(secret string, shareID uuid.UUID, itemID, party string) string {
	sid := shareID.String()
	return "/api/public/live/" + sid + "/" + url.PathEscape(itemID) + "/" + party + "/" +
		liveSignature(secret, sid, itemID, party) + "/master.m3u8"
}

// liveSessionKey is used as Jellyfin DeviceId/PlaySessionId suffix, so all
// viewers of the same party share one transcode job.
func liveSessionKey(shareID, itemID, party string) string {
	sum := sha256.Sum256([]byte(shareID + "\x00" + itemID + "\x00" + party))
	return "live-" + hex.EncodeToString(sum[:])[:24]
}

func isSegmentPath(u string) bool {
	if i := strings.IndexByte(u, '?'); i >= 0 {
		u = u[:i]
	}
	return strings.HasSuffix(u, ".ts") || strings.HasSuffix(u, ".m4s") || strings.HasSuffix(u, ".mp4")
}

func (p *StreamProxy) ServeLive(w http.ResponseWriter, r *http.Request) {
	shareIDStr := chi.URLParam(r, "shareId")
	itemID := chi.URLParam(r, "itemId")
	party := chi.URLParam(r, "party")
	sig := chi.URLParam(r, "sig")

	shareID, err := uuid.Parse(shareIDStr)
	if err != nil || itemID == "" || party == "" || p.cfg.BackendAPIKey == "" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	expected := liveSignature(p.cfg.BackendAPIKey, shareID.String(), itemID, party)
	if !hmac.Equal([]byte(sig), []byte(expected)) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	// Revoked or expired shares stop working right away for anything not
	// yet cached (playlists are never cached).
	share, err := p.db.GetShareByID(r.Context(), shareID)
	if err != nil || share == nil || !share.IsValid() {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "share not available", http.StatusForbidden)
		return
	}

	path := chi.URLParam(r, "*")
	if path == "" {
		path = "master.m3u8"
	}

	// The item comes from the signed path only; itemId/MediaSourceId in
	// the query cannot redirect the stream to a different item.
	q := r.URL.Query()
	q.Del("itemId")
	q.Set("MediaSourceId", itemID)
	key := liveSessionKey(shareID.String(), itemID, party)
	jellyfinURL := p.buildJellyfinStreamURL(key, itemID, path, q.Encode())

	p.proxyRequest(w, r, jellyfinURL, true)
}
