package catalog

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"

	"seatswift/internal/postgres"
)

// Invented titles with negative IDs, which can't clash with a real TMDb ID.
var demoMovies = []struct {
	title, overview, genre string
	runtime                int
	rating                 float64
}{
	{"The Last Monsoon", "A retired ferry captain returns to the flooded delta he once mapped.", "Drama", 128, 8.4},
	{"Signal Lost", "A deep-space relay crew hears a voice from their own future.", "Science Fiction", 141, 8.2},
	{"Paper Tigers", "Three forgers attempt one last job inside a national museum.", "Thriller", 119, 8.1},
	{"Midnight Tiffin", "A night-shift cook and a taxi driver trade recipes across Mumbai.", "Romance", 104, 7.9},
	{"Echoes of Ladakh", "A sound recordist chases a vanishing folk song across the high passes.", "Adventure", 133, 7.8},
	{"Checkmate at Dawn", "A teenage chess prodigy plays for her family's home.", "Drama", 112, 7.7},
	{"The Clockmaker's Debt", "An old debt comes due in a town where time runs slow.", "Fantasy", 125, 7.6},
	{"Saffron Skies", "Two rival pilots are forced to fly the same last mail route.", "Adventure", 137, 7.5},
	{"Cold Harbour", "A coastguard officer reopens the case that ended her father's career.", "Crime", 116, 7.4},
	{"Small Town Comets", "A school science club accidentally becomes a national story.", "Comedy", 98, 7.3},
}

// Seed creates five screens, a demo line-up and its schedule. It leaves alone
// whatever already exists, so running it twice is harmless.
func (s *Service) Seed(ctx context.Context) (shows int, err error) {
	err = s.db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := seedScreens(ctx, tx); err != nil {
			return fmt.Errorf("screens: %w", err)
		}
		return seedLineUp(ctx, tx)
	})
	if err != nil {
		return 0, fmt.Errorf("seed: %w", err)
	}
	s.forgetLineUp(ctx)
	return s.GenerateShows(ctx, ScheduleDays)
}

func seedScreens(ctx context.Context, q postgres.Querier) error {
	_, err := q.Exec(ctx, `
		WITH new_screens AS (
			INSERT INTO screens (name)
			SELECT 'Screen ' || n FROM generate_series(1, 5) n
			ON CONFLICT (name) DO NOTHING
			RETURNING id
		)
		INSERT INTO seats (screen_id, row_number, col_number, seat_code, price_paise)
		SELECT id, r, c, chr(64 + r) || c,
		       CASE WHEN r <= 5 THEN 20000 WHEN r <= 10 THEN 30000 ELSE 40000 END
		FROM new_screens, generate_series(1, 15) r, generate_series(1, 20) c
		ORDER BY id, r, c`)
	return err
}

func seedLineUp(ctx context.Context, tx pgx.Tx) error {
	var active int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM movies WHERE is_active").Scan(&active); err != nil || active > 0 {
		return err
	}

	ids := make([]int, 0, len(demoMovies))
	for i, m := range demoMovies {
		genres, err := json.Marshal([]map[string]string{{"name": m.genre}})
		if err != nil {
			return err
		}
		id, err := upsertExternalMovie(ctx, tx, tmdbMovie{
			ID: -(i + 1), Title: m.title, Overview: m.overview, Runtime: m.runtime,
			VoteAverage: m.rating, OriginalLanguage: "en", Popularity: float64(100 - i), Genres: genres,
		})
		if err != nil {
			return fmt.Errorf("movie %q: %w", m.title, err)
		}
		ids = append(ids, id)
	}
	return replaceLineUp(ctx, tx, ids)
}
