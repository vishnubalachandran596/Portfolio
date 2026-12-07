package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestShedRejectsSurplusAndReleases(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	h := Shed(1, time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
	}))

	go h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	<-started

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/about", nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("surplus request: got %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}

	// Static files are never shed.
	ok := false
	hs := Shed(1, time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { ok = true }))
	hs.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/static/css/style.css", nil))
	if !ok {
		t.Fatal("static request was not served")
	}

	close(release)
	// Once the first request finishes the slot is free again.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		rec = httptest.NewRecorder()
		go func() { <-started }()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
		if rec.Code != http.StatusServiceUnavailable {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("slot never released")
}

func TestShedSetsDeadline(t *testing.T) {
	var has bool
	h := Shed(2, time.Second)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, has = r.Context().Deadline()
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if !has {
		t.Fatal("request context has no deadline")
	}
}
