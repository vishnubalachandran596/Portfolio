// Package handler is the Vercel Go serverless entrypoint. Vercel's Go
// runtime treats every file under /api as its own function; this single
// catch-all function (routed here by vercel.json's rewrite rule) serves
// the entire app, reusing one Bootstrap()'d handlers.App across warm
// invocations of the same instance.
package handler

import (
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/vishnubalachandran596/portfolio/core/app"
)

var (
	mu       sync.Mutex
	routes   http.Handler
	initErr  error
	initTry  time.Time
	retryGap = 15 * time.Second
)

// ready returns the routes, bootstrapping on first use. A failed bootstrap
// (for example the pooler had no free client slot at cold start) is retried
// after retryGap rather than cached for the life of the instance, so one bad
// moment cannot leave a warm instance answering 503 forever.
func ready() (http.Handler, error) {
	mu.Lock()
	defer mu.Unlock()
	if routes != nil {
		return routes, nil
	}
	if initErr != nil && time.Since(initTry) < retryGap {
		return nil, initErr
	}
	initTry = time.Now()
	a, _, err := app.Bootstrap()
	if err != nil {
		initErr = err
		return nil, err
	}
	initErr = nil
	// Deliberately not deferring cleanup: the DB pool is reused across
	// warm invocations of this same serverless instance.
	routes = a.Routes()
	return routes, nil
}

// Handler is Vercel's entrypoint signature for a Go function.
func Handler(w http.ResponseWriter, r *http.Request) {
	h, err := ready()
	if err != nil {
		// The real reason (a migration or config problem) goes to the logs only;
		// it must never reach a visitor.
		log.Printf("bootstrap failed: %v", err)
		w.Header().Set("Retry-After", "30")
		http.Error(w, "The site is temporarily unavailable. Please try again in a minute.", http.StatusServiceUnavailable)
		return
	}
	h.ServeHTTP(w, r)
}
