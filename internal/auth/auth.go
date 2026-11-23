// Package auth owns accounts, passwords, one-time codes and sessions.
//
// A token carries the user's token_version, and every request compares it with
// the database. Incrementing the version revokes all of a user's tokens at once,
// which is what makes logout and password reset really end sessions.
package auth

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/singleflight"

	"seatswift/internal/apperr"
	"seatswift/internal/config"
	"seatswift/internal/postgres"
	"seatswift/internal/redisx"
	"seatswift/internal/ttlcache"
)

const (
	RoleUser     = "user"
	RoleOperator = "operator"
	RoleAdmin    = "admin"

	emailConstraint = "users_email_lower_key"
	revokedChannel  = "sessions:revoked:"
)

// User is the public view of an account. The password hash isn't a field, so it
// can't be serialised by accident.
type User struct {
	ID        int       `json:"id"`
	Email     string    `json:"email"`
	Name      string    `json:"name"`
	Mobile    *string   `json:"mobile"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Principal is who a request is acting as.
type Principal struct {
	ID           int
	Role         string
	TokenVersion int
}

type Service struct {
	db        *postgres.DB
	redis     *redisx.Client
	passwords *Passwords
	secret    []byte
	tokenTTL  time.Duration

	// sessions saves a query per request during a burst. An entry lives for a
	// couple of seconds and is dropped on every instance when a session ends, so
	// the TTL only matters if Redis can't deliver that message.
	sessions *ttlcache.Cache[int, Principal]
	loads    singleflight.Group
}

func NewService(db *postgres.DB, client *redisx.Client, cfg config.Auth) *Service {
	return &Service{
		db:        db,
		redis:     client,
		passwords: NewPasswords(cfg.BcryptCost),
		secret:    []byte(cfg.JWTSecret),
		tokenTTL:  cfg.TokenTTL,
		sessions:  ttlcache.New[int, Principal](cfg.SessionCacheTTL, 50_000),
	}
}

type claims struct {
	UserID       int `json:"id"`
	TokenVersion int `json:"tv"`
	jwt.RegisteredClaims
}

func (s *Service) IssueToken(userID, tokenVersion int) (string, error) {
	now := time.Now()
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims{
		UserID:       userID,
		TokenVersion: tokenVersion,
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(s.tokenTTL)),
		},
	}).SignedString(s.secret)
}

func errInvalidToken() error {
	return apperr.Unauthorized("INVALID_TOKEN", "Invalid or expired token")
}

// Authenticate turns a token into a Principal. The role comes from the database
// rather than the token, so a demotion doesn't wait for the token to expire.
func (s *Service) Authenticate(ctx context.Context, token string) (Principal, error) {
	var c claims
	// Pinning the algorithm is what defeats "alg": "none" and key confusion.
	_, err := jwt.ParseWithClaims(token, &c,
		func(*jwt.Token) (any, error) { return s.secret, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithExpirationRequired())
	if err != nil {
		return Principal{}, errInvalidToken()
	}

	if p, ok := s.sessions.Get(c.UserID); ok && p.TokenVersion == c.TokenVersion {
		return p, nil
	}

	// A mismatch may just mean the cached copy is old, so ask the database.
	p, err := s.loadPrincipal(ctx, c.UserID)
	if err != nil {
		return Principal{}, err
	}
	if p.TokenVersion != c.TokenVersion {
		return Principal{}, errInvalidToken()
	}
	return p, nil
}

func (s *Service) loadPrincipal(ctx context.Context, userID int) (Principal, error) {
	load := func() (any, error) {
		var p Principal
		// Shared between callers, so one of them leaving mustn't cancel it.
		err := s.db.Run(context.WithoutCancel(ctx), func(ctx context.Context, q postgres.Querier) error {
			return q.QueryRow(ctx, "SELECT id, role, token_version FROM users WHERE id = $1", userID).
				Scan(&p.ID, &p.Role, &p.TokenVersion)
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return p, errInvalidToken()
		}
		if err == nil {
			s.sessions.Set(userID, p)
		}
		return p, err
	}

	value, err, _ := s.loads.Do(strconv.Itoa(userID), load)
	return value.(Principal), err
}

// sessionEnded drops a cached session here and tells the other instances.
func (s *Service) sessionEnded(ctx context.Context, userID int) {
	s.sessions.Delete(userID)
	_ = s.redis.Publish(context.WithoutCancel(ctx), revokedChannel+strconv.Itoa(userID), nil)
}

// ListenForRevocations drops sessions ended on other instances, until ctx ends.
func (s *Service) ListenForRevocations(ctx context.Context) {
	s.redis.Subscribe(ctx, revokedChannel, func() {}, func(id, _ string) {
		if userID, err := strconv.Atoi(id); err == nil {
			s.sessions.Delete(userID)
		}
	})
}

const publicColumns = "id, email, name, mobile, role, created_at, updated_at"

func (u *User) fields() []any {
	return []any{&u.ID, &u.Email, &u.Name, &u.Mobile, &u.Role, &u.CreatedAt, &u.UpdatedAt}
}

type NewUser struct {
	Email, Name, Password, Role string
	Mobile                      *string
}

func (s *Service) CreateUser(ctx context.Context, n NewUser) (User, string, error) {
	hash, err := s.passwords.Hash(ctx, n.Password)
	if err != nil {
		return User{}, "", err
	}

	var u User
	var version int
	err = s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		return q.QueryRow(ctx, `
			INSERT INTO users (email, name, mobile, password_hash, role)
			VALUES ($1, $2, $3, $4, $5)
			RETURNING `+publicColumns+`, token_version`,
			n.Email, n.Name, n.Mobile, hash, n.Role).Scan(append(u.fields(), &version)...)
	})
	if postgres.IsUniqueViolation(err, emailConstraint) {
		return User{}, "", errEmailTaken("An account with this email already exists")
	}
	if err != nil {
		return User{}, "", err
	}

	token, err := s.IssueToken(u.ID, version)
	return u, token, err
}

func errEmailTaken(message string) error { return apperr.Conflict("EMAIL_TAKEN", message) }

func (s *Service) Login(ctx context.Context, email, password string) (User, string, error) {
	var u User
	var version int
	var hash *string
	err := s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		return q.QueryRow(ctx, `
			SELECT `+publicColumns+`, token_version, password_hash
			FROM users WHERE LOWER(email) = LOWER($1)`, email).Scan(append(u.fields(), &version, &hash)...)
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return User{}, "", err
	}

	// The connection is already back in the pool: hashing must not hold one.
	matches, err := s.passwords.Matches(ctx, hash, password)
	if err != nil {
		return User{}, "", err
	}
	if !matches {
		return User{}, "", apperr.Unauthorized("INVALID_CREDENTIALS", "Invalid email or password")
	}

	token, err := s.IssueToken(u.ID, version)
	return u, token, err
}

func (s *Service) UserByID(ctx context.Context, id int) (User, error) {
	var u User
	err := s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		return q.QueryRow(ctx, "SELECT "+publicColumns+" FROM users WHERE id = $1", id).Scan(u.fields()...)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return u, apperr.NotFound("NOT_FOUND", "User not found")
	}
	return u, err
}

func (s *Service) EmailExists(ctx context.Context, email string) (exists bool, err error) {
	err = s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		return q.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM users WHERE LOWER(email) = LOWER($1))", email).Scan(&exists)
	})
	return exists, err
}

// endSessions runs an UPDATE that bumps token_version and returns the user ID.
func (s *Service) endSessions(ctx context.Context, sql string, args ...any) error {
	var userID int
	err := s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		return q.QueryRow(ctx, sql, args...).Scan(&userID)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err == nil {
		s.sessionEnded(ctx, userID)
	}
	return err
}

// ChangePassword also ends every session the user has.
func (s *Service) ChangePassword(ctx context.Context, email, password string) error {
	hash, err := s.passwords.Hash(ctx, password)
	if err != nil {
		return err
	}
	return s.endSessions(ctx, `
		UPDATE users SET password_hash = $1, token_version = token_version + 1
		WHERE LOWER(email) = LOWER($2) RETURNING id`, hash, email)
}

func (s *Service) ChangeEmail(ctx context.Context, userID int, email string) error {
	err := s.endSessions(ctx,
		"UPDATE users SET email = $1, token_version = token_version + 1 WHERE id = $2 RETURNING id", email, userID)
	if postgres.IsUniqueViolation(err, emailConstraint) {
		return errEmailTaken("This email address is already in use")
	}
	return err
}

// Logout ends every session for this user, on every device.
func (s *Service) Logout(ctx context.Context, userID int) error {
	return s.endSessions(ctx, "UPDATE users SET token_version = token_version + 1 WHERE id = $1 RETURNING id", userID)
}
