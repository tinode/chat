package main

import (
	"container/list"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/gorilla/websocket"
	"github.com/tinode/chat/server/store"
	"github.com/tinode/chat/server/store/mock_store"
)

func newLPTestStore(t *testing.T) *SessionStore {
	t.Helper()
	old := globals.sessionStore
	t.Cleanup(func() { globals.sessionStore = old })
	// Avoid registering process-wide expvar counters repeatedly.
	globals.sessionStore = &SessionStore{
		sessCache:  make(map[string]*Session),
		lpSessions: make(map[string]*Session),
		lru:        list.New(),
		lifeTime:   time.Minute,
	}
	return globals.sessionStore
}

func TestLongPollLookup(t *testing.T) {
	ss := newLPTestStore(t)
	first, _ := ss.NewSession(httptest.NewRecorder(), "first")
	second, _ := ss.NewSession(httptest.NewRecorder(), "second")
	ws, _ := ss.NewSession(&websocket.Conn{}, "websocket")
	if first.lpToken == "" || first.lpToken == second.lpToken || ws.lpToken != "" {
		t.Fatal("expected distinct tokens only for long polling sessions")
	}
	for _, id := range []string{"", "unknown", first.sid, ws.sid} {
		if ss.GetLP(id) != nil {
			t.Fatalf("accepted invalid token %q", id)
		}
	}
	if ss.Get(first.lpToken) != nil || ss.Get(first.sid) != first {
		t.Fatal("internal lookup must use the internal ID only")
	}
	first.lastTouched = time.Time{}
	if ss.GetLP(second.lpToken) != second || ss.GetLP(first.lpToken) != first ||
		first.lastTouched.IsZero() || ss.lru.Front() != first.lpTracker {
		t.Fatal("token lookup did not refresh the matching session")
	}
	ss.Delete(first)
	if ss.GetLP(first.lpToken) != nil || ss.Get(first.sid) != nil || ss.lru.Len() != 1 {
		t.Fatal("deleted session still indexed")
	}
}

func TestLongPollExpiration(t *testing.T) {
	ss := newLPTestStore(t)
	stale, _ := ss.NewSession(httptest.NewRecorder(), "stale")
	live, _ := ss.NewSession(httptest.NewRecorder(), "live")
	stale.lastTouched = time.Now().Add(-2 * ss.lifeTime)
	// Creating another session triggers the LRU sweep.
	_, count := ss.NewSession(httptest.NewRecorder(), "new")
	if count != 2 || ss.lru.Len() != 2 || ss.GetLP(stale.lpToken) != nil || ss.Get(stale.sid) != nil {
		t.Fatal("expired session still indexed")
	}
	if ss.GetLP(live.lpToken) != live {
		t.Fatal("live session expired")
	}
}

func TestLongPollEviction(t *testing.T) {
	ss := newLPTestStore(t)
	victim, _ := ss.NewSession(httptest.NewRecorder(), "victim")
	skipped, _ := ss.NewSession(httptest.NewRecorder(), "skipped")
	other, _ := ss.NewSession(httptest.NewRecorder(), "other")
	victim.uid, skipped.uid, other.uid = 1, 1, 2
	ss.EvictUser(victim.uid, skipped.sid)
	if ss.GetLP(victim.lpToken) != nil || ss.Get(victim.sid) != nil || ss.lru.Len() != 2 {
		t.Fatal("evicted session still indexed")
	}
	for _, sess := range []*Session{skipped, other} {
		if ss.GetLP(sess.lpToken) != sess || ss.Get(sess.sid) != sess {
			t.Fatalf("unexpected eviction of %s", sess.sid)
		}
	}
}

func TestLongPollHTTPToken(t *testing.T) {
	ss := newLPTestStore(t)
	old := store.Store
	t.Cleanup(func() { store.Store = old })
	storage := mock_store.NewMockPersistentStorageInterface(gomock.NewController(t))
	storage.EXPECT().GetUidString().Return("internal")
	store.Store = storage
	logs := captureMessageLogs(t)

	// Sign a test application key for the HTTP handler.
	key := make([]byte, apikeyLength-apikeySignature)
	key[0] = apikeyVersion
	mac := hmac.New(md5.New, globals.apiKeySalt)
	mac.Write(key)
	apiKey := base64.URLEncoding.EncodeToString(mac.Sum(key))
	poll := func(sid string) *httptest.ResponseRecorder {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/?sid="+sid, nil)
		req.Header.Set("X-Tinode-APIKey", apiKey)
		rec := httptest.NewRecorder()
		serveLongPoll(rec, req)
		return rec
	}
	rec := poll("")
	var reply struct {
		Ctrl struct{ Params map[string]string }
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &reply) != nil {
		t.Fatalf("unexpected creation response: %d %s", rec.Code, rec.Body)
	}
	token := reply.Ctrl.Params["sid"]
	sess := ss.Get("internal")
	if sess == nil || token == "" || token != sess.lpToken {
		t.Fatal("creation did not return the public token")
	}
	sess.send <- []byte("queued")
	if poll(sess.sid).Code != http.StatusForbidden {
		t.Fatal("accepted internal session ID")
	}
	sess.remoteAddr = "previous"
	if got := poll(token); got.Code != http.StatusOK || got.Body.String() != "queued" {
		t.Fatal("public token did not retrieve queued message")
	}
	ss.Delete(sess)
	if poll(token).Code != http.StatusForbidden {
		t.Fatal("accepted deleted session token")
	}
	assertSecretNotLogged(t, logs.String(), token)
}
