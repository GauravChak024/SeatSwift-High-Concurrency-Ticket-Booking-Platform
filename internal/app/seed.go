package app

import (
	"context"
	"errors"

	"seatswift/internal/apperr"
	"seatswift/internal/auth"
)

// Logins for a local demo. Seed refuses to create them in production.
var demoUsers = []auth.NewUser{
	{Email: "admin@seatswift.com", Password: "admin123", Name: "Admin User", Role: auth.RoleAdmin},
	{Email: "operator@seatswift.com", Password: "operator123", Name: "Operator User", Role: auth.RoleOperator},
	{Email: "customer@seatswift.com", Password: "customer123", Name: "Demo Customer", Role: auth.RoleUser},
}

// Seed fills an empty database with a demo cinema. Running it again only adds
// what is missing.
func (a *App) Seed(ctx context.Context) error {
	shows, err := a.catalog.Seed(ctx)
	if err != nil {
		return err
	}
	if !a.cfg.IsProduction() {
		for _, user := range demoUsers {
			_, _, err := a.auth.CreateUser(ctx, user)
			if err != nil && !errors.Is(err, apperr.Conflict("EMAIL_TAKEN", "")) {
				return err
			}
		}
	}
	a.log.Info("seed complete", "newShows", shows)
	return nil
}
