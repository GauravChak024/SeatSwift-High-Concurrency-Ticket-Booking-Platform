package catalog

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/errgroup"

	"seatswift/internal/apperr"
	"seatswift/internal/config"
	"seatswift/internal/postgres"
)

const (
	imageBase         = "https://image.tmdb.org/t/p/w500"
	maxRuntimeMinutes = 180
	syncLockKey       = 7246131
)

type tmdbMovie struct {
	ID               int             `json:"id"`
	Title            string          `json:"title"`
	Overview         string          `json:"overview"`
	Runtime          int             `json:"runtime"`
	ReleaseDate      string          `json:"release_date"`
	PosterPath       string          `json:"poster_path"`
	BackdropPath     string          `json:"backdrop_path"`
	VoteAverage      float64         `json:"vote_average"`
	OriginalLanguage string          `json:"original_language"`
	Popularity       float64         `json:"popularity"`
	Genres           json.RawMessage `json:"genres"`
}

type tmdbClient struct {
	http *http.Client
	base string
	key  string
}

func newTMDB(cfg config.Catalog) *tmdbClient {
	return &tmdbClient{http: &http.Client{Timeout: 10 * time.Second}, base: cfg.TMDBBaseURL, key: cfg.TMDBKey}
}

func (c *tmdbClient) get(ctx context.Context, path string, into any) error {
	query := url.Values{"api_key": {c.key}, "language": {"en-US"}}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path+"?"+query.Encode(), nil)
	if err != nil {
		return errors.New("tmdb: invalid base URL")
	}
	response, err := c.http.Do(request)
	if err != nil {
		// A url.Error prints the whole URL, and the key is in it.
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			err = urlErr.Err
		}
		return fmt.Errorf("tmdb %s: %w", path, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("tmdb %s: %s", path, response.Status)
	}
	return json.NewDecoder(response.Body).Decode(into)
}

// popular fetches details for the popular list, four requests at a time. One
// failed detail request only loses that movie.
func (s *Service) popular(ctx context.Context) ([]tmdbMovie, error) {
	var page struct {
		Results []struct{ ID int }
	}
	if err := s.tmdb.get(ctx, "/movie/popular", &page); err != nil {
		return nil, err
	}
	results := page.Results[:min(20, len(page.Results))]

	movies := make([]tmdbMovie, len(results))
	var group errgroup.Group
	group.SetLimit(4)
	for i, result := range results {
		group.Go(func() error {
			if err := s.tmdb.get(ctx, fmt.Sprintf("/movie/%d", result.ID), &movies[i]); err != nil {
				s.log.WarnContext(ctx, "movie details not fetched", "err", err)
				movies[i] = tmdbMovie{}
			}
			return nil
		})
	}
	_ = group.Wait()

	return slices.DeleteFunc(movies, func(m tmdbMovie) bool {
		return m.Runtime <= 0 || m.Runtime > maxRuntimeMinutes
	}), nil
}

type SyncResult struct {
	Synced bool   `json:"synced"`
	Count  int    `json:"count,omitempty"`
	Reason string `json:"reason,omitempty"`
}

func (s *Service) syncingKey() string { return s.redis.Key("movies:syncing") }

func (s *Service) IsSyncing(ctx context.Context) bool {
	return s.redis.Try(ctx, "sync flag", func(ctx context.Context, rdb *redis.Client) error {
		return rdb.Get(ctx, s.syncingKey()).Err()
	})
}

// Configured reports whether there is a TMDb key to sync with.
func (s *Service) Configured() bool { return s.cfg.TMDBKey != "" }

// Sync replaces the line-up with the best of TMDb's popular list. Everything is
// fetched and checked before the swap, which is one transaction, so a failure at
// any point leaves the current line-up on sale.
func (s *Service) Sync(ctx context.Context) (SyncResult, error) {
	if !s.Configured() {
		return SyncResult{}, apperr.Unavailable("TMDB_NOT_CONFIGURED", "TMDB_API_KEY is not configured")
	}

	s.redis.Try(ctx, "sync flag", func(ctx context.Context, rdb *redis.Client) error {
		return rdb.Set(ctx, s.syncingKey(), "true", 5*time.Minute).Err()
	})
	defer s.redis.Try(context.WithoutCancel(ctx), "sync flag", func(ctx context.Context, rdb *redis.Client) error {
		return rdb.Del(ctx, s.syncingKey()).Err()
	})

	movies, err := s.popular(ctx)
	if err != nil {
		return SyncResult{}, err
	}
	if len(movies) < LineUpSize {
		return SyncResult{}, fmt.Errorf("only %d usable movies from TMDb, need %d", len(movies), LineUpSize)
	}
	slices.SortStableFunc(movies, func(a, b tmdbMovie) int {
		return cmp.Or(cmp.Compare(b.VoteAverage, a.VoteAverage), cmp.Compare(b.Popularity, a.Popularity))
	})
	movies = movies[:LineUpSize]

	ran, err := s.db.WithAdvisoryLock(ctx, syncLockKey, func(ctx context.Context) error {
		return s.db.InLongTx(ctx, time.Minute, func(ctx context.Context, tx pgx.Tx) error {
			ids := make([]int, 0, len(movies))
			for _, m := range movies {
				id, err := upsertExternalMovie(ctx, tx, m)
				if err != nil {
					return err
				}
				ids = append(ids, id)
			}
			if err := replaceLineUp(ctx, tx, ids); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `
				INSERT INTO system_config (key, value) VALUES ($1, $2)
				ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`,
				lastSyncKey, time.Now().UTC().Format(time.RFC3339Nano))
			return err
		})
	})
	if err != nil {
		return SyncResult{}, fmt.Errorf("replace line-up: %w", err)
	}
	if !ran {
		return SyncResult{Reason: "already_running"}, nil
	}

	s.forgetLineUp(ctx)
	if _, err := s.GenerateShows(ctx, ScheduleDays); err != nil {
		return SyncResult{}, err
	}
	return SyncResult{Synced: true, Count: len(movies)}, nil
}

func upsertExternalMovie(ctx context.Context, q postgres.Querier, m tmdbMovie) (id int, err error) {
	orNull := func(prefix, value string) *string {
		if value == "" {
			return nil
		}
		value = prefix + value
		return &value
	}
	genres := m.Genres
	if len(genres) == 0 || string(genres) == "null" {
		genres = json.RawMessage("[]")
	}
	err = q.QueryRow(ctx, `
		INSERT INTO external_movies
			(external_id, title, overview, runtime_minutes, release_date,
			 poster_url, backdrop_url, rating, language, popularity, genres)
		VALUES ($1, $2, $3, $4, $5::text::date, $6, $7, $8::float8, $9, $10::float8, $11)
		ON CONFLICT (external_id) DO UPDATE SET
			title = EXCLUDED.title, overview = EXCLUDED.overview,
			runtime_minutes = EXCLUDED.runtime_minutes, release_date = EXCLUDED.release_date,
			poster_url = EXCLUDED.poster_url, backdrop_url = EXCLUDED.backdrop_url,
			rating = EXCLUDED.rating, language = EXCLUDED.language,
			popularity = EXCLUDED.popularity, genres = EXCLUDED.genres
		RETURNING id`,
		m.ID, m.Title, m.Overview, m.Runtime, orNull("", m.ReleaseDate),
		orNull(imageBase, m.PosterPath), orNull(imageBase, m.BackdropPath),
		m.VoteAverage, m.OriginalLanguage, m.Popularity, genres).Scan(&id)
	return id, err
}

// SyncDue reports whether the line-up is old enough to replace.
func (s *Service) SyncDue(ctx context.Context) (bool, error) {
	if !s.Configured() {
		return false, nil
	}
	last, err := s.LastSync(ctx)
	if err != nil {
		return false, err
	}
	return last == nil || time.Since(*last) >= s.cfg.RefreshEvery, nil
}
