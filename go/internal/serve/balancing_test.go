package serve

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/identity"
)

func TestPublicFeedConditionalAndDrain(t *testing.T) {
	s := newTestServerForAudience(identity.Audience{Kind: identity.AudiencePublic}, nil)
	now := time.Now()
	s.now = func() time.Time { return now }
	open := true
	s.SetAdmissionGate(func() bool { return open })
	fetch := func(method, match, auth string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/gnss/api/v2/global", nil)
		if match != "" {
			r.Header.Set("If-None-Match", match)
		}
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		s.http.Handler.ServeHTTP(w, r)
		return w
	}
	first := fetch("GET", "", "")
	tag := first.Header().Get("ETag")
	if first.Code != 200 || tag == "" || first.Body.Len() == 0 {
		t.Fatalf("first %d %s", first.Code, tag)
	}
	for _, method := range []string{"GET", "HEAD"} {
		for _, match := range []string{tag, `"other", ` + strings.TrimPrefix(tag, "W/"), "*"} {
			w := fetch(method, match, "")
			if w.Code != 304 || w.Body.Len() != 0 || w.Header().Get("ETag") != tag || w.Header().Get("Vary") != audienceVary || w.Header().Get("Cache-Control") != "public, max-age=30" {
				t.Fatalf("conditional %s %s: %d %v", method, match, w.Code, w.Header())
			}
		}
	}
	if w := fetch("GET", tag, "Bearer ignored"); w.Code != 200 || w.Header().Get("ETag") != "" || w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("credentialed public request: %d %v", w.Code, w.Header())
	}
	now = now.Add(time.Minute)
	s.refresh("global")
	if w := fetch("GET", tag, ""); w.Code != 200 || w.Header().Get("ETag") == tag {
		t.Fatalf("stale validator reused: %d %v", w.Code, w.Header())
	}
	open = false
	for _, path := range []string{"/gnss/api/v2/global", "/gnss/events"} {
		w := httptest.NewRecorder()
		s.http.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodHead, path, nil))
		if w.Code != 503 || w.Header().Get("Retry-After") == "" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("drain %s: %d %v", path, w.Code, w.Header())
		}
	}
	open = true
	if w := fetch("GET", "", ""); w.Code != 200 {
		t.Fatal(w.Code)
	}
}

func TestPrivateFeedNeverReusesPublicValidator(t *testing.T) {
	s := testServer(nil)
	r := httptest.NewRequest(http.MethodGet, "/gnss/api/v2/global", nil)
	r.Header.Set("If-None-Match", "*")
	w := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(w, r)
	if w.Code != 200 || w.Header().Get("ETag") != "" || w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("private feed %d %v", w.Code, w.Header())
	}
}

func TestWarmupRetriesAcrossPolicyReset(t *testing.T) {
	s := testServer(nil)
	s.beforeCacheAdmission = func() {
		s.beforeCacheAdmission = nil
		s.policyEpochs.Advance([]identity.Audience{s.audience}, time.Now())
	}
	if s.refreshAll() {
		t.Fatal("cache warmup crossed a policy reset")
	}
	if !s.refreshAll() {
		t.Fatal("clean refresh failed to finish warmup")
	}
}
