// Package seatmap serves the state of every seat at a show. It is the most
// requested endpoint during a sale, and the one where stale data hurts.
//
// Each show has a version token in Redis, replaced after every change commits.
// A map is cached under the version that was read before querying Postgres. A
// slow reader holding old data therefore writes it to a key nobody will ask for
// again. Deleting the key on change, the usual approach, lets that same reader
// put stale data straight back.
//
// Content under one version never changes, so it can also be kept in process
// memory. A hit costs one tiny Redis GET instead of moving 35 KB.
package seatmap

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"

	"seatswift/internal/apperr"
	"seatswift/internal/metrics"
	"seatswift/internal/postgres"
	"seatswift/internal/redisx"
	"seatswift/internal/ttlcache"
)

const (
	// A safety net only. Changes invalidate straight away.
	cacheTTL   = 30 * time.Second
	versionTTL = 24 * time.Hour
)

// Map is a rendered seat map, ready to send.
type Map struct {
	Body []byte
	ETag string
	// Hit is false if this request had to ask Postgres.
	Hit bool
}

type localKey struct {
	show    int
	version string
}

type Store struct {
	db      *postgres.DB
	redis   *redisx.Client
	metrics *metrics.Metrics
	local   *ttlcache.Cache[localKey, Map]
	flights singleflight.Group
}

func NewStore(db *postgres.DB, client *redisx.Client, m *metrics.Metrics) *Store {
	return &Store{db: db, redis: client, metrics: m, local: ttlcache.New[localKey, Map](cacheTTL, 2048)}
}

func (s *Store) versionKey(show int) string {
	return s.redis.Key("seatmap:{", strconv.Itoa(show), "}:version")
}

func (s *Store) bodyKey(show int, version string) string {
	return s.redis.Key("seatmap:{", strconv.Itoa(show), "}:", version)
}

// A missing version gets a fresh unique one. A counter would restart from zero
// after Redis lost its data, and could bring an old version back to life.
var currentVersion = redis.NewScript(`
local version = redis.call('GET', KEYS[1])
if not version then
	version = ARGV[1]
	redis.call('SET', KEYS[1], version, 'EX', ARGV[2])
end
return version
`)

// Get returns the map for a show, or a 404 error.
func (s *Store) Get(ctx context.Context, show int) (Map, error) {
	var version string
	cacheable := s.redis.Try(ctx, "seat map version", func(ctx context.Context, rdb *redis.Client) (err error) {
		version, err = currentVersion.Run(ctx, rdb, []string{s.versionKey(show)}, rand.Text(), int(versionTTL.Seconds())).Text()
		return err
	})

	if cacheable {
		if m, ok := s.local.Get(localKey{show, version}); ok {
			s.metrics.SeatMapReads.WithLabelValues("local").Inc()
			return m, nil
		}
		if m, ok := s.fromRedis(ctx, show, version); ok {
			s.metrics.SeatMapReads.WithLabelValues("redis").Inc()
			return m, nil
		}
	}

	// Everyone who misses at once shares one query. The version is part of the
	// key, so a request that follows a change can't join a query from before it.
	flight := s.flights.DoChan(strconv.Itoa(show)+":"+version, func() (any, error) {
		// Detached: the first caller leaving must not fail all the others.
		return s.load(context.WithoutCancel(ctx), show, version, cacheable)
	})
	select {
	case result := <-flight:
		if result.Err != nil {
			return Map{}, result.Err
		}
		source := "database"
		if result.Shared {
			source = "shared"
		}
		s.metrics.SeatMapReads.WithLabelValues(source).Inc()
		return result.Val.(Map), nil
	case <-ctx.Done():
		return Map{}, ctx.Err()
	}
}

func (s *Store) fromRedis(ctx context.Context, show int, version string) (Map, bool) {
	var cached []byte
	if !s.redis.Try(ctx, "seat map read", func(ctx context.Context, rdb *redis.Client) (err error) {
		cached, err = rdb.Get(ctx, s.bodyKey(show, version)).Bytes()
		return err
	}) {
		return Map{}, false
	}
	m := Map{Body: cached, ETag: etag(cached), Hit: true}
	s.local.Set(localKey{show, version}, m)
	return m, true
}

func (s *Store) load(ctx context.Context, show int, version string, cacheable bool) (Map, error) {
	rendered, err := s.query(ctx, show)
	if err != nil {
		return Map{}, err
	}
	m := Map{Body: rendered, ETag: etag(rendered)}
	if cacheable {
		s.redis.Try(ctx, "seat map write", func(ctx context.Context, rdb *redis.Client) error {
			return rdb.Set(ctx, s.bodyKey(show, version), rendered, cacheTTL).Err()
		})
		cached := m
		cached.Hit = true
		s.local.Set(localKey{show, version}, cached)
	}
	return m, nil
}

func etag(b []byte) string {
	sum := sha256.Sum256(b)
	return `"` + hex.EncodeToString(sum[:12]) + `"`
}

// InvalidateIn adds the invalidation to a pipeline. It must run after the change
// has committed, or a reader could cache the old state under the new version.
func (s *Store) InvalidateIn(ctx context.Context, pipe redis.Pipeliner, show int) {
	pipe.Set(ctx, s.versionKey(show), rand.Text(), versionTTL)
}

type seat struct {
	ID         int    `json:"seatId"`
	InstanceID int    `json:"seatInstanceId"`
	Code       string `json:"seatCode"`
	Row        int    `json:"row"`
	Col        int    `json:"col"`
	Price      int    `json:"price"`
	Status     string `json:"status"`
}

type ref struct {
	ID    int    `json:"id"`
	Name  string `json:"name,omitempty"`
	Title string `json:"title,omitempty"`
}

type document struct {
	Success bool `json:"success"`
	Show    struct {
		ID      int       `json:"id"`
		StartAt time.Time `json:"startAt"`
		EndAt   time.Time `json:"endAt"`
		Screen  ref       `json:"screen"`
		Movie   ref       `json:"movie"`
	} `json:"show"`
	Seats map[int][]seat `json:"seats"`
}

func (s *Store) query(ctx context.Context, show int) ([]byte, error) {
	doc := document{Success: true, Seats: map[int][]seat{}}
	err := s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		rows, err := q.Query(ctx, `
			SELECT s.id, s.start_at, s.end_at, sc.id, sc.name, m.id, e.title,
			       seat.id, si.id, seat.seat_code, seat.row_number, seat.col_number, seat.price_paise,
			       -- A lapsed hold can be taken straight away, so show it as free.
			       CASE WHEN si.status = 'held' AND si.hold_until <= now() THEN 'free' ELSE si.status END
			FROM shows s
			JOIN screens sc ON sc.id = s.screen_id
			JOIN movies m ON m.id = s.movie_id
			JOIN external_movies e ON e.id = m.external_movie_id
			JOIN seat_instances si ON si.show_id = s.id
			JOIN seats seat ON seat.id = si.seat_id
			WHERE s.id = $1
			ORDER BY seat.row_number, seat.col_number`, show)
		if err != nil {
			return err
		}
		var one seat
		_, err = pgx.ForEachRow(rows, []any{
			&doc.Show.ID, &doc.Show.StartAt, &doc.Show.EndAt, &doc.Show.Screen.ID, &doc.Show.Screen.Name,
			&doc.Show.Movie.ID, &doc.Show.Movie.Title,
			&one.ID, &one.InstanceID, &one.Code, &one.Row, &one.Col, &one.Price, &one.Status,
		}, func() error {
			doc.Seats[one.Row] = append(doc.Seats[one.Row], one)
			return nil
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("load seat map: %w", err)
	}
	if len(doc.Seats) == 0 {
		return nil, apperr.NotFound("SHOW_NOT_FOUND", "Show not found")
	}
	return json.Marshal(doc)
}
