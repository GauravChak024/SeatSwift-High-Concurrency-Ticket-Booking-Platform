// Package catalog owns the movie line-up and the show schedule.
package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"seatswift/internal/apperr"
	"seatswift/internal/config"
	"seatswift/internal/ist"
	"seatswift/internal/postgres"
	"seatswift/internal/redisx"
)

const (
	// ScheduleDays is how far ahead shows are generated.
	ScheduleDays = 14
	LineUpSize   = 10

	lineUpTTL   = 5 * time.Minute
	lastSyncKey = "last_movie_sync_at"
)

type Service struct {
	db    *postgres.DB
	redis *redisx.Client
	tmdb  *tmdbClient
	cfg   config.Catalog
	log   *slog.Logger
}

func NewService(db *postgres.DB, client *redisx.Client, cfg config.Catalog, log *slog.Logger) *Service {
	return &Service{db: db, redis: client, tmdb: newTMDB(cfg), cfg: cfg, log: log}
}

type Movie struct {
	ID          int             `json:"id"`
	Position    int             `json:"position"`
	ExternalID  int             `json:"externalId"`
	Title       string          `json:"title"`
	Overview    *string         `json:"overview"`
	Runtime     *int            `json:"runtime"`
	PosterURL   *string         `json:"posterUrl"`
	BackdropURL *string         `json:"backdropUrl"`
	Rating      *float64        `json:"rating"`
	Language    *string         `json:"language"`
	ReleaseDate *string         `json:"releaseDate"`
	Popularity  *float64        `json:"popularity"`
	Genres      json.RawMessage `json:"genres"`
	StartDate   string          `json:"startDate"`
	EndDate     string          `json:"endDate"`
}

const selectMovie = `
	SELECT m.id, m.position, e.external_id, e.title, e.overview, e.runtime_minutes,
	       e.poster_url, e.backdrop_url, e.rating::float8, e.language, e.release_date::text,
	       e.popularity::float8, e.genres, m.start_date::text, m.end_date::text
	FROM movies m
	JOIN external_movies e ON e.id = m.external_movie_id`

// LineUp is what the landing page needs. LastSync is nil until the first sync.
type LineUp struct {
	Movies   []Movie    `json:"movies"`
	LastSync *time.Time `json:"lastSync"`
}

func (s *Service) lineUpKey() string { return s.redis.Key("movies:lineup") }

func (s *Service) LineUp(ctx context.Context) (LineUp, error) {
	var l LineUp
	if s.redis.Try(ctx, "line-up read", func(ctx context.Context, rdb *redis.Client) error {
		raw, err := rdb.Get(ctx, s.lineUpKey()).Bytes()
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, &l)
	}) {
		return l, nil
	}

	err := s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		rows, err := q.Query(ctx, selectMovie+" WHERE m.is_active ORDER BY m.position")
		if err != nil {
			return err
		}
		if l.Movies, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Movie]); err != nil {
			return err
		}
		l.LastSync, err = lastSync(ctx, q)
		return err
	})
	if err != nil {
		return LineUp{}, fmt.Errorf("load line-up: %w", err)
	}

	if len(l.Movies) > 0 {
		s.redis.Try(ctx, "line-up write", func(ctx context.Context, rdb *redis.Client) error {
			raw, err := json.Marshal(l)
			if err != nil {
				return err
			}
			return rdb.Set(ctx, s.lineUpKey(), raw, lineUpTTL).Err()
		})
	}
	return l, nil
}

func (s *Service) forgetLineUp(ctx context.Context) {
	s.redis.Try(ctx, "line-up invalidate", func(ctx context.Context, rdb *redis.Client) error {
		return rdb.Del(ctx, s.lineUpKey()).Err()
	})
}

// Movie also finds retired movies, because past bookings still link to them.
func (s *Service) Movie(ctx context.Context, id int) (Movie, error) {
	var m Movie
	err := s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		rows, err := q.Query(ctx, selectMovie+" WHERE m.id = $1", id)
		if err != nil {
			return err
		}
		m, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Movie])
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return m, apperr.NotFound("MOVIE_NOT_FOUND", "Movie not found")
	}
	return m, err
}

type Show struct {
	ID             int       `json:"id"`
	MovieID        int       `json:"movie_id"`
	ScreenID       int       `json:"screen_id"`
	StartAt        time.Time `json:"start_at"`
	EndAt          time.Time `json:"end_at"`
	ScreenName     string    `json:"screen_name"`
	MovieTitle     string    `json:"movie_title"`
	AvailableSeats int       `json:"available_seats"`
	TotalSeats     int       `json:"total_seats"`
}

// ShowFilter narrows a listing. Date is an IST calendar day. Without one, only
// upcoming shows are returned.
type ShowFilter struct {
	MovieID  int
	Date     *string
	ScreenID *int
}

func (s *Service) Shows(ctx context.Context, f ShowFilter) (shows []Show, err error) {
	err = s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		rows, err := q.Query(ctx, `
			SELECT s.id, s.movie_id, s.screen_id, s.start_at, s.end_at, sc.name, e.title,
			       counts.available, counts.total
			FROM shows s
			JOIN screens sc ON sc.id = s.screen_id
			JOIN movies m ON m.id = s.movie_id
			JOIN external_movies e ON e.id = m.external_movie_id
			CROSS JOIN LATERAL (
				SELECT count(*) FILTER (
				           WHERE si.status = 'free' OR (si.status = 'held' AND si.hold_until <= now())
				       )::int AS available,
				       count(*)::int AS total
				FROM seat_instances si WHERE si.show_id = s.id
			) counts
			WHERE s.movie_id = $1
			  AND CASE WHEN $2::date IS NULL THEN s.start_at >= now()
			           ELSE (s.start_at AT TIME ZONE $4)::date = $2::date END
			  AND ($3::int IS NULL OR s.screen_id = $3)
			ORDER BY s.start_at, sc.name`,
			f.MovieID, f.Date, f.ScreenID, ist.Name)
		if err != nil {
			return err
		}
		shows, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Show])
		return err
	})
	if shows == nil {
		shows = []Show{}
	}
	return shows, err
}

// RequireShow returns a 404 error if the show doesn't exist.
func (s *Service) RequireShow(ctx context.Context, id int) error {
	var exists bool
	err := s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		return q.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM shows WHERE id = $1)", id).Scan(&exists)
	})
	if err == nil && !exists {
		return apperr.NotFound("SHOW_NOT_FOUND", "Show not found")
	}
	return err
}

func lastSync(ctx context.Context, q postgres.Querier) (*time.Time, error) {
	var raw string
	err := q.QueryRow(ctx, "SELECT value FROM system_config WHERE key = $1", lastSyncKey).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	at, err := time.Parse(time.RFC3339Nano, raw)
	return &at, err
}

func (s *Service) LastSync(ctx context.Context) (at *time.Time, err error) {
	err = s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		at, err = lastSync(ctx, q)
		return err
	})
	return at, err
}
