package httpapi

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"time"

	"seatswift/internal/apperr"
	"seatswift/internal/auth"
	"seatswift/internal/ops"
)

// about is what the support page shows. It needs no login, because the moment it
// is wanted most is when something, perhaps logging in, isn't working.
func (s *Server) about(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	return ok(w, s.ops.About(r.Context()))
}

// status is the rest of the support page: services, workers and jobs.
func (s *Server) status(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	return ok(w, s.ops.Status(r.Context()))
}

// staffRoutes are for the people running the cinema: the gate, and admins.
func (s *Server) staffRoutes(route router) {
	route("GET /api/version", s.about)
	route("GET /api/status", s.status)

	gate := requireRole(auth.RoleOperator, auth.RoleAdmin)
	route("POST /api/operator/validate", s.checkIn, s.authenticate, gate)
	route("GET /api/operator/booking/{code}", s.previewBooking, s.authenticate, gate)

	admin := requireRole(auth.RoleAdmin)
	route("GET /api/admin/workers", s.listWorkers, s.authenticate, admin)
	route("POST /api/admin/workers/{name}/run", s.runWorker, s.authenticate, admin)
	route("GET /api/admin/jobs", s.listJobs, s.authenticate, admin)
	route("GET /api/admin/jobs/{id}", s.getJob, s.authenticate, admin)
	route("POST /api/admin/jobs/{id}/retry", s.retryJob, s.authenticate, admin)
	route("GET /api/admin/webhooks", s.listWebhooks, s.authenticate, admin)
}

func (s *Server) checkIn(w http.ResponseWriter, r *http.Request) error {
	in, err := decode[struct {
		BookingCode     string
		SeatInstanceIDs []recordID
	}](w, r)
	if err != nil {
		return err
	}
	limit := s.cfg.Booking.MaxSeatsPerShow // No booking can hold more.
	if err := firstError(
		check(in.BookingCode != "" && len(in.BookingCode) <= 32, "bookingCode: must be 1 to 32 characters"),
		check(len(in.SeatInstanceIDs) <= limit, "seatInstanceIds: maximum "+strconv.Itoa(limit)+" seats"),
	); err != nil {
		return err
	}
	var only []int
	for _, id := range in.SeatInstanceIDs {
		only = append(only, int(id))
	}

	entry, err := s.bookings.CheckIn(r.Context(), in.BookingCode, only)
	if err != nil {
		return err
	}
	if !entry.Allow {
		return writeJSON(w, http.StatusBadRequest, body{"success": false, "allowEntry": false, "reason": entry.Reason})
	}
	return ok(w, body{"success": true, "allowEntry": true, "details": entry.Details})
}

func (s *Server) previewBooking(w http.ResponseWriter, r *http.Request) error {
	view, err := s.bookings.Preview(r.Context(), r.PathValue("code"))
	if err != nil {
		return err
	}
	return ok(w, body{"success": true, "booking": view})
}

func (s *Server) listWorkers(w http.ResponseWriter, r *http.Request) error {
	workers, err := s.ops.Workers(r.Context())
	if err != nil {
		return err
	}
	return ok(w, body{"success": true, "workers": workers})
}

func (s *Server) runWorker(w http.ResponseWriter, r *http.Request) error {
	name := r.PathValue("name")
	// A movie sync takes longer than an ordinary request is allowed.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 25*time.Second)
	defer cancel()
	result, err := s.workers.RunNow(ctx, name)
	if err != nil {
		return err
	}
	return ok(w, body{"success": true, "worker": name, "result": result})
}

// queryInt reads a bounded whole number from the query string.
func queryInt(r *http.Request, name string, fallback, low, high int) (int, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < low || n > high {
		return 0, apperr.Validation(name + ": must be between " + strconv.Itoa(low) + " and " + strconv.Itoa(high))
	}
	return n, nil
}

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) error {
	limit, limitErr := queryInt(r, "limit", 25, 1, 100)
	offset, offsetErr := queryInt(r, "offset", 0, 0, 1<<30)
	f := ops.JobFilter{Status: r.URL.Query().Get("status"), Type: r.URL.Query().Get("type"), Limit: limit, Offset: offset}
	known := []string{"", "pending", "processing", "done", "dead"}
	if err := firstError(limitErr, offsetErr,
		check(slices.Contains(known, f.Status), "status: must be pending, processing, done or dead")); err != nil {
		return err
	}

	jobs, total, err := s.ops.Jobs(r.Context(), f)
	if err != nil {
		return err
	}
	return ok(w, body{"success": true, "total": total, "limit": limit, "offset": offset, "jobs": jobs})
}

func (s *Server) oneJob(w http.ResponseWriter, r *http.Request, find func(context.Context, int) (ops.Job, error)) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	job, err := find(r.Context(), id)
	if err != nil {
		return err
	}
	return ok(w, body{"success": true, "job": job})
}

func (s *Server) getJob(w http.ResponseWriter, r *http.Request) error {
	return s.oneJob(w, r, s.ops.Job)
}

func (s *Server) retryJob(w http.ResponseWriter, r *http.Request) error {
	return s.oneJob(w, r, s.ops.Retry)
}

func (s *Server) listWebhooks(w http.ResponseWriter, r *http.Request) error {
	limit, err := queryInt(r, "limit", 25, 1, 100)
	if err != nil {
		return err
	}
	events, err := s.ops.Webhooks(r.Context(), limit)
	if err != nil {
		return err
	}
	return ok(w, body{"success": true, "events": events})
}
