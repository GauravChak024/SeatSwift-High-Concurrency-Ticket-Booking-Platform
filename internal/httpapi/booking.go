package httpapi

import (
	"fmt"
	"net/http"
	"regexp"

	"seatswift/internal/booking"
)

var idempotencyKey = regexp.MustCompile(`^[\w.:-]{1,255}$`)

func (s *Server) bookingRoutes(route router) {
	route("POST /api/bookings/reserve", s.reserve, s.authenticate)
	route("GET /api/bookings/user/all", s.bookingHistory, s.authenticate)
	route("GET /api/bookings/user/pending", s.pendingBooking, s.authenticate)
	route("GET /api/bookings/{id}", s.getBooking, s.authenticate)
	route("DELETE /api/bookings/{id}", s.cancelBooking, s.authenticate)
}

func (s *Server) reserve(w http.ResponseWriter, r *http.Request) error {
	in, err := decode[struct {
		ShowID  recordID
		SeatIDs []recordID
	}](w, r)
	if err != nil {
		return err
	}
	key := r.Header.Get("Idempotency-Key")
	limit := s.cfg.Booking.MaxSeatsPerBooking
	if err := firstError(
		check(in.ShowID > 0, "showId: must be a positive whole number"),
		check(len(in.SeatIDs) > 0, "seatIds: select at least one seat"),
		check(len(in.SeatIDs) <= limit, fmt.Sprintf("seatIds: maximum %d seats allowed per booking", limit)),
		check(key == "" || idempotencyKey.MatchString(key), "idempotency-key: invalid key"),
	); err != nil {
		return err
	}

	request := booking.Request{UserID: principal(r).ID, ShowID: int(in.ShowID), IdempotencyKey: key}
	for _, id := range in.SeatIDs {
		request.SeatIDs = append(request.SeatIDs, int(id))
	}
	receipt, err := s.bookings.Reserve(r.Context(), request)
	if err != nil {
		return err
	}
	return ok(w, receipt)
}

func (s *Server) bookingHistory(w http.ResponseWriter, r *http.Request) error {
	items, err := s.bookings.History(r.Context(), principal(r).ID)
	if err != nil {
		return err
	}
	return ok(w, body{"success": true, "bookings": items})
}

func (s *Server) pendingBooking(w http.ResponseWriter, r *http.Request) error {
	pending, err := s.bookings.Pending(r.Context(), principal(r).ID)
	if err != nil {
		return err
	}
	return ok(w, body{"success": true, "hasPending": pending != nil, "reservation": pending})
}

func (s *Server) getBooking(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	reservation, err := s.bookings.Get(r.Context(), principal(r).ID, id)
	if err != nil {
		return err
	}
	return ok(w, body{"success": true, "reservation": reservation})
}

func (s *Server) cancelBooking(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	if err := s.bookings.Cancel(r.Context(), principal(r).ID, id); err != nil {
		return err
	}
	return ok(w, body{"success": true, "message": "Reservation cancelled"})
}
