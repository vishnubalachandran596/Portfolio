package middleware

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Shed bounds the work one instance takes on at once and gives every
// request a deadline.
//
//   - At most maxInFlight non-static requests run at a time per instance;
//     the surplus gets an immediate 503 with Retry-After, answered without
//     touching the database, so a flood cannot queue up behind the pool and
//     hold client slots on Supabase's pooler (EMAXCONN, outage 2026-12-07).
//   - Each request's context carries a deadline. Handlers pass it to every
//     query, so a stuck or slow request releases its connection when the
//     deadline fires instead of holding it until the platform kills the
//     function.
//
// The semaphore is per-instance and holds nothing that must survive a
// request, so it is safe on stateless serverless (ARCHITECTURE.md §9). It
// cannot bound the number of instances: that is the edge rate limit's job
// (Vercel Firewall), see docs/ARCHITECTURE.md.
func Shed(maxInFlight int, timeout time.Duration) func(http.Handler) http.Handler {
	sem := make(chan struct{}, maxInFlight)
	retryAfter := strconv.Itoa(5)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Static files never touch the database; shedding them would only
			// break the layout of the pages that do get through.
			if strings.HasPrefix(r.URL.Path, "/static/") {
				next.ServeHTTP(w, r)
				return
			}
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			default:
				w.Header().Set("Retry-After", retryAfter)
				w.Header().Set("Cache-Control", "no-store")
				http.Error(w, "The site is busy. Please try again in a few seconds.", http.StatusServiceUnavailable)
				return
			}
			// Admin and cron work (uploads, bulk email, reindex) legitimately
			// runs longer than a page render; it keeps the function's own limit.
			if strings.HasPrefix(r.URL.Path, "/admin/") || strings.HasPrefix(r.URL.Path, "/internal/") {
				next.ServeHTTP(w, r)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), timeout)
			defer cancel()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
