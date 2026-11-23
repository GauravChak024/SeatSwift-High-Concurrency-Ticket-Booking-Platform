package httpapi

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"seatswift/internal/apperr"
	"seatswift/internal/auth"
	"seatswift/internal/ratelimit"
)

type principalKey struct{}

// principal is only valid behind authenticate.
func principal(r *http.Request) auth.Principal {
	p, _ := r.Context().Value(principalKey{}).(auth.Principal)
	return p
}

func (s *Server) authenticate(next handlerFunc) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if scheme != "Bearer" || token == "" {
			return apperr.Unauthorized("MISSING_TOKEN", "Access token is required")
		}
		p, err := s.auth.Authenticate(r.Context(), token)
		if err != nil {
			return err
		}
		return next(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	}
}

// requireRole goes after authenticate.
func requireRole(roles ...string) middleware {
	return func(next handlerFunc) handlerFunc {
		return func(w http.ResponseWriter, r *http.Request) error {
			if !slices.Contains(roles, principal(r).Role) {
				return apperr.Forbidden("Insufficient permissions")
			}
			return next(w, r)
		}
	}
}

// withDeadline bounds the whole request, whatever it ends up waiting for.
func (s *Server) withDeadline(next handlerFunc) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
		defer cancel()
		return next(w, r.WithContext(ctx))
	}
}

func (s *Server) limitRequests(next handlerFunc) handlerFunc {
	if s.apiLimit == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) error {
		if _, err := s.hit(w, r, s.apiLimit, "Too many requests. Please slow down."); err != nil {
			return err
		}
		return next(w, r)
	}
}

// limitAttempts charges every request. It guards routes that send an email: the
// email is the cost, so a request that works must not be free, or anyone could
// use this server to flood strangers' inboxes and use up its mail quota.
func (s *Server) limitAttempts(next handlerFunc) handlerFunc {
	if s.authLimit == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) error {
		if _, err := s.hit(w, r, s.authLimit, "Too many attempts. Please try again later."); err != nil {
			return err
		}
		return next(w, r)
	}
}

// limitFailures only charges for failed attempts, so signing in normally never
// uses up the allowance.
func (s *Server) limitFailures(next handlerFunc) handlerFunc {
	if s.authLimit == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) error {
		result, err := s.hit(w, r, s.authLimit, "Too many attempts. Please try again later.")
		if err != nil {
			return err
		}
		err = next(w, r)
		if err == nil {
			s.authLimit.Undo(context.WithoutCancel(r.Context()), result)
		}
		return err
	}
}

func (s *Server) hit(w http.ResponseWriter, r *http.Request, limiter *ratelimit.Limiter, message string) (ratelimit.Result, error) {
	result := limiter.Hit(r.Context(), s.clientIP(r))
	reset := strconv.Itoa(int(result.Reset.Seconds()) + 1)

	w.Header().Set("RateLimit-Policy", fmt.Sprintf("%d;w=%d", result.Limit, int(result.Window.Seconds())))
	w.Header().Set("RateLimit", fmt.Sprintf("limit=%d, remaining=%d, reset=%s", result.Limit, result.Remaining, reset))
	if !result.Allowed {
		w.Header().Set("Retry-After", reset)
		return result, apperr.TooMany("RATE_LIMITED", message)
	}
	return result, nil
}

// clientIP trusts X-Forwarded-For only as far as our own proxies wrote it. Each
// proxy appends the address it saw, so with one proxy the last entry is real and
// anything before it could have been sent by the client.
func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustedProxies > 0 {
		hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		if i := len(hops) - s.cfg.TrustedProxies; i >= 0 {
			if ip := net.ParseIP(strings.TrimSpace(hops[i])); ip != nil {
				return ip.String()
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Add("Vary", "Origin")
		origin := r.Header.Get("Origin")
		if origin == "" || !slices.Contains(s.cfg.AllowedOrigins, origin) {
			next.ServeHTTP(w, r)
			return
		}

		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Access-Control-Expose-Headers", "ETag, X-Request-Id, X-Cache-Hit")
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE")
			h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, Idempotency-Key, If-None-Match")
			h.Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
