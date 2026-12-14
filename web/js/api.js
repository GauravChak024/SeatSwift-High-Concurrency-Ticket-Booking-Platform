/**
 * Every call to the backend goes through here.
 */

// nginx serves the pages and proxies the API, so both share one origin.
export const API_BASE_URL = '/api';

/** Turns an error response into an Error that keeps the status and body. */
async function apiError(response, fallback) {
    const body = await response.json().catch(() => ({}));
    const error = new Error(body.error || fallback);
    error.status = response.status;
    error.response = body;
    return error;
}

function authHeaders() {
    return { Authorization: `Bearer ${localStorage.getItem('authToken')}` };
}

/**
 * Sends one request and returns the parsed body. A failed one throws an Error
 * that keeps the status and body, so a page can react to a specific code.
 */
async function request(method, path, { body, signedIn = false, headers = {}, fallback = 'Request failed' } = {}) {
    const response = await fetch(`${API_BASE_URL}${path}`, {
        method,
        headers: {
            ...(body === undefined ? {} : { 'Content-Type': 'application/json' }),
            ...(signedIn ? authHeaders() : {}),
            ...headers,
        },
        body: body === undefined ? undefined : JSON.stringify(body),
    });
    if (!response.ok) throw await apiError(response, fallback);
    return response.json();
}

let currentUser = JSON.parse(localStorage.getItem('user')) || null;
let authToken = localStorage.getItem('authToken') || null;

export const auth = {
    getCurrentUser() {
        return currentUser;
    },

    isAuthenticated() {
        return !!authToken;
    },

    setAuth(user, token) {
        currentUser = user;
        authToken = token;
        localStorage.setItem('user', JSON.stringify(user));
        localStorage.setItem('authToken', token);
    },

    clearAuth() {
        currentUser = null;
        authToken = null;
        localStorage.removeItem('user');
        localStorage.removeItem('authToken');
    },

    requestSignupOTP(email) {
        return request('POST', '/auth/signup/request-otp', { body: { email }, fallback: 'Failed to request OTP' });
    },

    async verifySignupOTP(email, otp, name, mobile, password) {
        const data = await request('POST', '/auth/signup/verify', {
            body: { email, otp, name, mobile, password }, fallback: 'Signup verification failed',
        });
        this.setAuth(data.user, data.token);
        return data;
    },

    async login(email, password) {
        const data = await request('POST', '/auth/login', { body: { email, password }, fallback: 'Login failed' });
        this.setAuth(data.user, data.token);
        return data;
    },

    async logout() {
        // Signed out here whatever the server says: the token is gone either way.
        await request('POST', '/auth/logout', { signedIn: true }).catch(() => {});
        this.clearAuth();
    },

    requestPasswordReset(email) {
        return request('POST', '/auth/password/reset/request', {
            body: { email }, fallback: 'Failed to send reset code',
        });
    },

    confirmPasswordReset(email, otp, newPassword) {
        return request('POST', '/auth/password/reset/confirm', {
            body: { email, otp, newPassword }, fallback: 'Failed to reset password',
        });
    },

    requestEmailChange(newEmail) {
        return request('POST', '/auth/email/change/request', {
            body: { newEmail }, signedIn: true, fallback: 'Failed to send verification code',
        });
    },

    confirmEmailChange(newEmail, otp) {
        return request('POST', '/auth/email/change/confirm', {
            body: { newEmail, otp }, signedIn: true, fallback: 'Failed to change email',
        });
    },
};

function toMovie(movie) {
    return { ...movie, genres: movie.genres || [] };
}

export const movies = {
    async getAll() {
        const data = await request('GET', '/movies', { fallback: 'Failed to fetch movies' });
        return {
            movies: data.movies.map(toMovie),
            syncing: data.syncing || false,
            lastSyncTime: data.lastSyncTime ? new Date(data.lastSyncTime) : null,
        };
    },

    async getById(id) {
        const data = await request('GET', `/movies/${id}`, { fallback: 'Failed to fetch movie' });
        return toMovie(data.movie);
    },

    async getShows(movieId, date = null) {
        const query = date ? `?date=${encodeURIComponent(date)}` : '';
        const data = await request('GET', `/movies/${movieId}/shows${query}`, { fallback: 'Failed to fetch shows' });
        return data.shows.map((show) => ({
            id: show.id,
            movieId: show.movie_id,
            screenId: show.screen_id,
            screenName: show.screen_name,
            startTime: show.start_at,
            endTime: show.end_at,
            availableSeats: show.available_seats,
            totalSeats: show.total_seats,
        }));
    },
};

function parseSeatMap(data) {
    const seats = Object.values(data.seats).flat().map((seat) => ({
        id: seat.seatInstanceId,
        seatId: seat.seatId,
        row: seat.row,
        col: seat.col,
        seatCode: seat.seatCode,
        status: seat.status,
        price: seat.price, // In paise, as set by the server.
    }));
    return { show: data.show, seats };
}

export const shows = {
    async getSeats(showId) {
        const response = await fetch(`${API_BASE_URL}/shows/${showId}/seats`);
        if (!response.ok) throw await apiError(response, 'Failed to fetch seats');
        return { ...parseSeatMap(await response.json()), etag: response.headers.get('ETag') };
    },

    // Same, but returns null when the map is unchanged (304).
    async getSeatsIfChanged(showId, etag) {
        const response = await fetch(`${API_BASE_URL}/shows/${showId}/seats`, {
            headers: etag ? { 'If-None-Match': etag } : {},
            cache: 'no-store',
        });
        if (response.status === 304) return null;
        if (!response.ok) throw await apiError(response, 'Failed to fetch seats');
        return { ...parseSeatMap(await response.json()), etag: response.headers.get('ETag') };
    },
};

export const bookings = {
    async createReservation(showId, seatIds) {
        const data = await request('POST', '/bookings/reserve', {
            body: { showId, seatIds },
            signedIn: true,
            // A retry of this click gets the first answer back instead of a second hold.
            headers: { 'Idempotency-Key': `${Date.now()}-${Math.random()}` },
            fallback: 'Failed to create reservation',
        });
        return {
            success: true,
            reservationId: data.reservationId,
            paymentUrl: `/payment.html?reservationId=${data.reservationId}`,
            totalAmount: data.amount,
            expiresAt: data.expiresAt,
        };
    },

    async getReservation(reservationId) {
        const data = await request('GET', `/bookings/${reservationId}`, { signedIn: true, fallback: 'Failed to load reservation' });
        return data.reservation;
    },

    async getPendingReservation() {
        const data = await request('GET', '/bookings/user/pending', { signedIn: true, fallback: 'Failed to load pending reservation' });
        return data.reservation;
    },

    async getMyBookings() {
        const data = await request('GET', '/bookings/user/all', { signedIn: true, fallback: 'Failed to load bookings' });
        return data.bookings;
    },

    cancelReservation(reservationId) {
        return request('DELETE', `/bookings/${reservationId}`, { signedIn: true, fallback: 'Failed to cancel reservation' });
    },
};

export const payments = {
    async getPublishableKey() {
        const data = await request('GET', '/payments/config', { fallback: 'Failed to load payment configuration' });
        return data.publishableKey;
    },

    createIntent(reservationId) {
        return request('POST', '/payments/create-intent', {
            body: { reservationId }, signedIn: true, fallback: 'Failed to create payment intent',
        });
    },

    verify(paymentIntentId, reservationId) {
        return request('POST', '/payments/verify', {
            body: { paymentIntentId, reservationId }, signedIn: true, fallback: 'Payment verification failed',
        });
    },
};

export const operatorApi = {
    async getBooking(code) {
        const data = await request('GET', `/operator/booking/${encodeURIComponent(code)}`, {
            signedIn: true, fallback: 'Failed to fetch booking',
        });
        return data.booking;
    },

    // A refusal at the gate comes back as a 400 with a reason, which is an answer
    // to show rather than an error.
    async checkIn(bookingCode, seatInstanceIds) {
        try {
            return await request('POST', '/operator/validate', {
                body: { bookingCode, ...(seatInstanceIds.length > 0 ? { seatInstanceIds } : {}) },
                signedIn: true,
                fallback: 'Check-in failed',
            });
        } catch (error) {
            if (error.response && 'allowEntry' in error.response) return error.response;
            throw error;
        }
    },
};
