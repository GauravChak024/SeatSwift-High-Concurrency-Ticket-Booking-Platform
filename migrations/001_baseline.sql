-- SeatSwift baseline schema.
--
-- Time values are TIMESTAMPTZ so an instant means the same thing whatever
-- timezone the API process or the database session runs in.
-- Money is stored as integer minor units (paise) to avoid float rounding.

CREATE TABLE users (
    id              SERIAL PRIMARY KEY,
    email           VARCHAR(255) NOT NULL,
    name            VARCHAR(255) NOT NULL,
    mobile          VARCHAR(20),
    password_hash   VARCHAR(255),
    role            VARCHAR(20) NOT NULL DEFAULT 'user'
                    CHECK (role IN ('user', 'operator', 'admin')),
    -- Embedded in each JWT. Incrementing it revokes every token issued before.
    token_version   INTEGER NOT NULL DEFAULT 0,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX users_email_lower_key ON users (LOWER(email));

CREATE TABLE external_movies (
    id              SERIAL PRIMARY KEY,
    external_id     INTEGER NOT NULL UNIQUE,
    title           VARCHAR(500) NOT NULL,
    poster_url      TEXT,
    backdrop_url    TEXT,
    overview        TEXT,
    runtime_minutes INTEGER CHECK (runtime_minutes <= 180),
    language        VARCHAR(10),
    release_date    DATE,
    popularity      NUMERIC(12, 3),
    rating          NUMERIC(3, 1),
    genres          JSONB NOT NULL DEFAULT '[]',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- A movie's run. Rows are retired, never deleted, because shows and therefore
-- financial records hang off them.
CREATE TABLE movies (
    id                SERIAL PRIMARY KEY,
    external_movie_id INTEGER NOT NULL REFERENCES external_movies(id),
    position          INTEGER NOT NULL CHECK (position BETWEEN 1 AND 10),
    start_date        DATE NOT NULL,
    end_date          DATE NOT NULL,
    is_active         BOOLEAN NOT NULL DEFAULT true,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (end_date >= start_date)
);

-- Positions only have to be unique among the current line-up. A plain UNIQUE
-- here made every sync fail once the previous run had lapsed.
CREATE UNIQUE INDEX movies_active_position_key ON movies (position) WHERE is_active;

CREATE TABLE screens (
    id          SERIAL PRIMARY KEY,
    name        VARCHAR(100) NOT NULL UNIQUE,
    rows        INTEGER NOT NULL DEFAULT 15,
    cols        INTEGER NOT NULL DEFAULT 20,
    total_seats INTEGER NOT NULL DEFAULT 300,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE seats (
    id          SERIAL PRIMARY KEY,
    screen_id   INTEGER NOT NULL REFERENCES screens(id),
    row_number  INTEGER NOT NULL CHECK (row_number BETWEEN 1 AND 15),
    col_number  INTEGER NOT NULL CHECK (col_number BETWEEN 1 AND 20),
    seat_code   VARCHAR(10) NOT NULL,
    price_paise INTEGER NOT NULL CHECK (price_paise > 0),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (screen_id, row_number, col_number),
    UNIQUE (screen_id, seat_code)
);

CREATE TABLE shows (
    id         SERIAL PRIMARY KEY,
    movie_id   INTEGER NOT NULL REFERENCES movies(id),
    screen_id  INTEGER NOT NULL REFERENCES screens(id),
    start_at   TIMESTAMPTZ NOT NULL,
    end_at     TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (screen_id, start_at),
    CHECK (end_at > start_at)
);

CREATE INDEX idx_shows_movie_start ON shows (movie_id, start_at);

CREATE TABLE reservations (
    id                       SERIAL PRIMARY KEY,
    show_id                  INTEGER NOT NULL REFERENCES shows(id),
    user_id                  INTEGER NOT NULL REFERENCES users(id),
    status                   VARCHAR(20) NOT NULL DEFAULT 'pending'
                             CHECK (status IN ('pending', 'confirmed', 'cancelled', 'expired', 'checked_in')),
    ticket_subtotal          INTEGER NOT NULL CHECK (ticket_subtotal > 0),
    total_amount             INTEGER NOT NULL CHECK (total_amount >= ticket_subtotal),
    booking_code             VARCHAR(6) NOT NULL UNIQUE,
    hold_expires_at          TIMESTAMPTZ NOT NULL,
    stripe_payment_intent_id VARCHAR(255) UNIQUE,
    created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at               TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_reservations_user_created ON reservations (user_id, created_at DESC);
CREATE INDEX idx_reservations_show ON reservations (show_id);

-- The "one unfinished checkout per user" rule, enforced where a race can't get
-- past it. An application-level check let six parallel requests all succeed.
CREATE UNIQUE INDEX reservations_one_pending_per_user
    ON reservations (user_id) WHERE status = 'pending';

-- Lets the expiry sweeper find its work without scanning finished bookings.
CREATE INDEX idx_reservations_pending_expiry
    ON reservations (hold_expires_at) WHERE status = 'pending';

-- The live state of one seat at one show. This is the row concurrency control
-- locks, and the table constraints make illegal states unrepresentable.
CREATE TABLE seat_instances (
    id             SERIAL PRIMARY KEY,
    show_id        INTEGER NOT NULL REFERENCES shows(id),
    seat_id        INTEGER NOT NULL REFERENCES seats(id),
    status         VARCHAR(20) NOT NULL DEFAULT 'free'
                   CHECK (status IN ('free', 'held', 'booked', 'checked_in')),
    hold_until     TIMESTAMPTZ,
    reservation_id INTEGER REFERENCES reservations(id),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (show_id, seat_id),
    CONSTRAINT seat_owner_matches_status
        CHECK ((status = 'free') = (reservation_id IS NULL)),
    CONSTRAINT seat_hold_matches_status
        CHECK ((status = 'held') = (hold_until IS NOT NULL))
);

CREATE INDEX idx_seat_instances_show ON seat_instances (show_id);
CREATE INDEX idx_seat_instances_reservation ON seat_instances (reservation_id)
    WHERE reservation_id IS NOT NULL;

-- Immutable record of which seats a reservation covered. seat_instances is
-- released on cancel or expiry, so history has to live here.
CREATE TABLE reservation_seats (
    reservation_id   INTEGER NOT NULL REFERENCES reservations(id),
    seat_instance_id INTEGER NOT NULL REFERENCES seat_instances(id),
    seat_code        VARCHAR(10) NOT NULL,
    price_paise      INTEGER NOT NULL,
    PRIMARY KEY (reservation_id, seat_instance_id)
);

CREATE INDEX idx_reservation_seats_instance ON reservation_seats (seat_instance_id);

CREATE TABLE payments (
    id                  SERIAL PRIMARY KEY,
    reservation_id      INTEGER NOT NULL REFERENCES reservations(id),
    provider            VARCHAR(50) NOT NULL DEFAULT 'stripe',
    provider_payment_id VARCHAR(255) NOT NULL,
    amount_paise        INTEGER NOT NULL,
    currency            VARCHAR(3) NOT NULL DEFAULT 'inr',
    status              VARCHAR(20) NOT NULL
                        CHECK (status IN ('captured', 'refund_pending', 'refunded', 'failed')),
    provider_response   JSONB,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (provider, provider_payment_id)
);

CREATE INDEX idx_payments_reservation ON payments (reservation_id);

-- Scoped per user: a shared key space let one user replay another's response.
-- request_hash rejects a reused key sent with a different body.
CREATE TABLE idempotency_keys (
    user_id       INTEGER NOT NULL REFERENCES users(id),
    key           VARCHAR(255) NOT NULL,
    request_hash  CHAR(64) NOT NULL,
    response_body JSONB NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, key)
);

CREATE INDEX idx_idempotency_created ON idempotency_keys (created_at);

CREATE TABLE system_config (
    key        VARCHAR(100) PRIMARY KEY,
    value      TEXT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE FUNCTION set_updated_at() RETURNS TRIGGER AS $$
BEGIN
    NEW.updated_at = now();
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER users_updated_at BEFORE UPDATE ON users
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE TRIGGER external_movies_updated_at BEFORE UPDATE ON external_movies
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE TRIGGER movies_updated_at BEFORE UPDATE ON movies
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE TRIGGER seat_instances_updated_at BEFORE UPDATE ON seat_instances
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE TRIGGER reservations_updated_at BEFORE UPDATE ON reservations
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE TRIGGER payments_updated_at BEFORE UPDATE ON payments
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
