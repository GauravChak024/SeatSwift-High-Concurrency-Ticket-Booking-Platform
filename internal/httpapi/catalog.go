package httpapi

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"seatswift/internal/apperr"
	"seatswift/internal/auth"
	"seatswift/internal/catalog"
)

func (s *Server) catalogRoutes(route router) {
	route("GET /api/movies", s.listMovies)
	route("GET /api/movies/{id}", s.getMovie)
	route("GET /api/movies/{id}/shows", s.listShows)
	route("POST /api/movies/sync", s.syncMovies, s.authenticate, requireRole(auth.RoleAdmin))
	route("GET /api/shows/{id}/seats", s.seatMap)
}

func (s *Server) listMovies(w http.ResponseWriter, r *http.Request) error {
	lineUp, err := s.catalog.LineUp(r.Context())
	if err != nil {
		return err
	}
	// Whatever is live keeps being served during a refresh, so "syncing" is only
	// interesting before there is anything to show.
	syncing := len(lineUp.Movies) == 0 && s.catalog.IsSyncing(r.Context())
	return ok(w, body{
		"success": true, "movies": lineUp.Movies, "syncing": syncing,
		"lastSyncTime": lineUp.LastSync,
	})
}

func (s *Server) getMovie(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	movie, err := s.catalog.Movie(r.Context(), id)
	if err != nil {
		return err
	}
	return ok(w, body{"success": true, "movie": movie})
}

func (s *Server) listShows(w http.ResponseWriter, r *http.Request) error {
	movieID, err := pathID(r, "id")
	if err != nil {
		return err
	}
	filter := catalog.ShowFilter{MovieID: movieID}

	query := r.URL.Query()
	if date := query.Get("date"); date != "" {
		if _, err := time.Parse(time.DateOnly, date); err != nil {
			return apperr.Validation("date: must be YYYY-MM-DD")
		}
		filter.Date = &date
	}
	if raw := query.Get("screenId"); raw != "" {
		screenID, err := parseID(raw)
		if err != nil {
			return apperr.Validation("screenId: must be a positive whole number")
		}
		filter.ScreenID = &screenID
	}

	shows, err := s.catalog.Shows(r.Context(), filter)
	if err != nil {
		return err
	}
	return ok(w, body{"success": true, "shows": shows})
}

// syncTimeout covers a new line-up with two weeks of shows, which is 84,000 seats
// and far more work than a request normally does.
const syncTimeout = 2 * time.Minute

func (s *Server) syncMovies(w http.ResponseWriter, r *http.Request) error {
	// The shows are made after the line-up has been swapped. If the request's own
	// deadline or a closed tab stopped it in between, films would be on sale with
	// nothing to book.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), syncTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(syncTimeout))

	result, err := s.catalog.Sync(ctx)
	if err != nil {
		if isExpected(err) {
			return err
		}
		s.log.ErrorContext(r.Context(), "manual movie sync failed", "err", err)
		return apperr.New(http.StatusBadGateway, "SYNC_FAILED", "Movie sync failed. The current line-up is unchanged.")
	}
	response := body{"success": true, "synced": result.Synced}
	if result.Synced {
		response["count"] = result.Count
	} else {
		response["reason"] = result.Reason
	}
	return ok(w, response)
}

func (s *Server) seatMap(w http.ResponseWriter, r *http.Request) error {
	showID, err := pathID(r, "id")
	if err != nil {
		return err
	}
	m, err := s.seats.Get(r.Context(), showID)
	if err != nil {
		return err
	}

	h := w.Header()
	h.Set("ETag", m.ETag)
	// Revalidate every time: a stale seat map sells a seat that's gone.
	h.Set("Cache-Control", "private, no-cache")
	h.Set("X-Cache-Hit", strconv.FormatBool(m.Hit))
	if sameETag(r.Header.Get("If-None-Match"), m.ETag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	h.Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(m.Body)
	return nil
}

// sameETag compares the way If-None-Match should: weakly. nginx turns a strong
// tag into a weak one when it compresses a response, so an exact comparison would
// never match for a browser behind it.
func sameETag(header, etag string) bool {
	for candidate := range strings.SplitSeq(header, ",") {
		if strings.TrimPrefix(strings.TrimSpace(candidate), "W/") == etag {
			return true
		}
	}
	return false
}
