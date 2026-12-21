/**
 * Generates the Postman collection and local environment.
 *
 * Requests are defined here rather than in the exported JSON, which is thousands
 * of lines and painful to review. Run: node postman/build-collection.mjs
 */

import { writeFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const here = dirname(fileURLToPath(import.meta.url));

const bearer = (variable) => ({ type: 'bearer', bearer: [{ key: 'token', value: `{{${variable}}}`, type: 'string' }] });
const AS_CUSTOMER = bearer('customerToken');
const AS_OPERATOR = bearer('operatorToken');
const AS_ADMIN = bearer('adminToken');
const NO_AUTH = { type: 'noauth' };

const json = (value) => JSON.stringify(value, null, 2);

function request(name, method, path, options = {}) {
    const {
        auth = NO_AUTH,
        body,
        headers = [],
        query = [],
        description = '',
        pre = [],
        test = [],
        expect = [200],
        base = 'baseUrl',
    } = options;

    const [cleanPath] = path.split('?');
    const url = {
        raw: `{{${base}}}${cleanPath}${query.filter((q) => !q.disabled).length ? `?${query.filter((q) => !q.disabled).map((q) => `${q.key}=${q.value}`).join('&')}` : ''}`,
        host: [`{{${base}}}`],
        path: cleanPath.split('/').filter(Boolean),
    };
    if (query.length > 0) url.query = query;

    const event = [];
    if (pre.length > 0) event.push({ listen: 'prerequest', script: { type: 'text/javascript', exec: pre } });
    event.push({
        listen: 'test',
        script: {
            type: 'text/javascript',
            exec: [
                `pm.test('responds with ${expect.join(' or ')}', () => pm.expect(pm.response.code).to.be.oneOf(${JSON.stringify(expect)}));`,
                ...test,
            ],
        },
    });

    const item = {
        name,
        event,
        request: {
            auth,
            method,
            header: [
                ...(body ? [{ key: 'Content-Type', value: 'application/json' }] : []),
                ...headers,
            ],
            url,
            description,
        },
        response: [],
    };
    if (body) {
        item.request.body = {
            mode: 'raw',
            raw: typeof body === 'string' ? body : json(body),
            options: { raw: { language: 'json' } },
        };
    }
    return item;
}

const folder = (name, description, item) => ({ name, description, item });

const save = (variable, expression) =>
    `if (pm.response.code < 300) { pm.environment.set('${variable}', ${expression}); }`;

const login = (name, emailVar, passwordVar, tokenVar) => request(name, 'POST', '/api/auth/login', {
    body: { email: `{{${emailVar}}}`, password: `{{${passwordVar}}}` },
    description: 'Stores the JWT in the environment, so later requests in this collection are authenticated automatically.',
    test: [
        `${save(tokenVar, 'pm.response.json().token')}`,
        "pm.test('returns a token and never the password hash', () => { const b = pm.response.json(); pm.expect(b.token).to.be.a('string'); pm.expect(b.user).to.not.have.property('password_hash'); });",
    ],
});

// Signs the event exactly as Stripe does: HMAC-SHA256 of "<timestamp>.<raw body>".
const SIGN_WEBHOOK = [
    "pm.environment.set('webhookEventId', 'evt_postman_' + pm.variables.replaceIn('{{$guid}}'));",
    "if (!pm.environment.get('paymentIntentId')) { pm.environment.set('paymentIntentId', 'pi_postman_' + Date.now()); }",
    'const body = pm.variables.replaceIn(pm.request.body.raw);',
    'pm.request.body.update(body);',
    'const timestamp = Math.floor(Date.now() / 1000);',
    "const signature = CryptoJS.HmacSHA256(`${timestamp}.${body}`, pm.environment.get('stripeWebhookSecret')).toString(CryptoJS.enc.Hex);",
    "pm.request.headers.upsert({ key: 'Stripe-Signature', value: `t=${timestamp},v1=${signature}` });",
];

const WEBHOOK_EVENT = `{
  "id": "{{webhookEventId}}",
  "object": "event",
  "type": "payment_intent.succeeded",
  "data": {
    "object": {
      "id": "{{paymentIntentId}}",
      "object": "payment_intent",
      "amount": {{reservationAmount}},
      "currency": "inr",
      "status": "succeeded",
      "metadata": { "reservationId": "{{reservationId}}" }
    }
  }
}`;

const items = [
    folder('0. Start here - sign in', 'Run this folder first. It signs in the three seeded demo users and stores their tokens in the environment.', [
        login('Login as customer', 'customerEmail', 'customerPassword', 'customerToken'),
        login('Login as operator', 'operatorEmail', 'operatorPassword', 'operatorToken'),
        login('Login as admin', 'adminEmail', 'adminPassword', 'adminToken'),
    ]),

    folder('1. Monitoring - jobs and workers (admin)', [
        'Everything an operator of this system needs: whether workers are running, when they last ran, what is in the job queue, and what failed.',
        '',
        'Worker health values: `healthy`, `failing` (last run errored), `stale` (stopped running), `never_run`.',
        'Job status values: `pending`, `processing`, `done`, `dead` (exhausted its retries, needs attention).',
    ].join('\n'), [
        request('Worker status and last runs', 'GET', '/api/admin/workers', {
            auth: AS_ADMIN,
            description: 'For each worker: health, last start/finish/success/failure, duration, last result, last error, next run, and run counts. The data lives in Postgres, so it covers workers running in other processes and survives restarts.',
            test: [
                "pm.test('lists all three workers', () => pm.expect(pm.response.json().workers.map((w) => w.name)).to.eql(['expiry', 'outbox', 'maintenance']));",
            ],
        }),
        request('Run expiry sweeper now', 'POST', '/api/admin/workers/expiry/run', {
            auth: AS_ADMIN,
            description: 'Releases lapsed seat holds immediately instead of waiting for the next interval.',
        }),
        request('Run outbox worker now', 'POST', '/api/admin/workers/outbox/run', {
            auth: AS_ADMIN,
            description: 'Processes one batch of due jobs: emails, refunds, payment-intent cancellations.',
        }),
        request('Run maintenance now', 'POST', '/api/admin/workers/maintenance/run', {
            auth: AS_ADMIN,
            description: 'Prunes old records, syncs movies if due, and extends the rolling 14-day show schedule.',
        }),
        request('List jobs', 'GET', '/api/admin/jobs', {
            auth: AS_ADMIN,
            query: [
                { key: 'status', value: 'pending', description: 'pending, processing, done or dead', disabled: true },
                { key: 'type', value: 'booking.confirmation_email', description: 'Filter by job type', disabled: true },
                { key: 'limit', value: '25', description: '1 to 100, default 25' },
                { key: 'offset', value: '0', description: 'For pagination' },
            ],
            description: 'Newest first. Enable the query parameters to filter.',
            test: [
                "if (pm.response.json().jobs?.length) { pm.environment.set('jobId', pm.response.json().jobs[0].id); }",
            ],
        }),
        request('List dead jobs (needs attention)', 'GET', '/api/admin/jobs', {
            auth: AS_ADMIN,
            query: [{ key: 'status', value: 'dead' }],
            description: 'Jobs that exhausted their retries. `last_error` says why. Use "Retry a job" once the cause is fixed.',
        }),
        request('Job details', 'GET', '/api/admin/jobs/{{jobId}}', {
            auth: AS_ADMIN,
            description: 'Payload, attempts, next attempt time and last error for one job. `jobId` is set by "List jobs".',
            expect: [200, 400, 404],
        }),
        request('Retry a job', 'POST', '/api/admin/jobs/{{jobId}}/retry', {
            auth: AS_ADMIN,
            description: 'Re-queues a `dead` or `pending` job with fresh attempts. Returns 409 if it is already `done` or `processing`.',
            expect: [200, 400, 404, 409],
        }),
        request('Recent Stripe webhooks', 'GET', '/api/admin/webhooks', {
            auth: AS_ADMIN,
            query: [{ key: 'limit', value: '25' }],
            description: 'Stripe events the system has processed, newest first. A repeat delivery of one of these ids is ignored.',
        }),
    ]),

    folder('2. Health and metrics', 'For load balancers and Prometheus. These go straight to one API instance through `instanceUrl`, because nginx does not expose them.', [
        request('Liveness', 'GET', '/healthz', {
            base: 'instanceUrl',
            description: 'Is the process alive? Checks no dependencies, so a database outage does not restart every container.',
        }),
        request('Readiness', 'GET', '/readyz', {
            base: 'instanceUrl',
            description: 'Should this instance receive traffic? 503 if Postgres is down. Redis being down returns 200 with `status: degraded`, because bookings still work without it.',
            expect: [200, 503],
        }),
        request('Prometheus metrics', 'GET', '/metrics', {
            base: 'instanceUrl',
            description: 'Latency histograms, reservation outcomes, fast-path hit rates, outbox results, cache hit rates, SSE connections and pool usage. Requires `Authorization: Bearer <METRICS_TOKEN>` when a token is configured, and is closed in production without one.',
        }),
    ]),

    folder('3. Catalogue', 'Public browsing.', [
        request('Running version', 'GET', '/api/version', {
            description: 'Which commit this instance was built from, and whether it can reach Postgres and Redis. `modified` is true if the build had changes that were not committed. The support page at `/support` shows the same.',
            test: ["pm.test('says what it is', () => pm.expect(pm.response.json()).to.include.keys('build', 'instance', 'database', 'redis', 'schema'));"],
        }),
        request('System status', 'GET', '/api/status', {
            description: 'Health of every dependency, what each background worker last did and when it runs next, and the job queue by type. Public, so it says that something failed but not the error text. Admins get that from "Worker status and last runs".',
            test: ["pm.test('covers services, workers and jobs', () => { const b = pm.response.json(); pm.expect(b.services).to.have.length(6); pm.expect(b.workers).to.have.length(3); pm.expect(b.jobs).to.have.length(5); });"],
        }),
        request('Trigger movie sync (admin)', 'POST', '/api/movies/sync', {
            auth: AS_ADMIN,
            description: 'Replaces the line-up from TMDb. Existing bookings are kept. Returns 503 if `TMDB_API_KEY` is not set, and 502 if TMDb fails, in both cases leaving the line-up unchanged.',
            expect: [200, 502, 503],
        }),
        request('List movies', 'GET', '/api/movies', {
            description: 'The current line-up. Served from a Redis cache, with Postgres as fallback.',
            test: [
                // Position 6 plays the 12:00 and 20:00 slots, so it has a bookable show for most of the day.
                "const movies = pm.response.json().movies;",
                "pm.test('has a line-up', () => pm.expect(movies.length).to.be.above(0));",
                "pm.environment.set('movieId', (movies.find((m) => m.position === 6) || movies[0]).id);",
            ],
        }),
        request('Movie details', 'GET', '/api/movies/{{movieId}}'),
        request('Upcoming shows for a movie', 'GET', '/api/movies/{{movieId}}/shows', {
            query: [
                { key: 'date', value: '2026-01-31', description: 'Only this IST calendar day, YYYY-MM-DD. Also includes shows in progress.', disabled: true },
                { key: 'screenId', value: '1', description: 'Only this screen', disabled: true },
            ],
            description: 'Stores the soonest show for the booking flow. Booking is limited to today by default: set `BOOKING_WINDOW_DAYS=1` on the server to allow tomorrow, which is useful late in the evening.',
            test: [
                'const shows = pm.response.json().shows;',
                "pm.test('has an upcoming show', () => pm.expect(shows.length).to.be.above(0));",
                "if (shows.length) { pm.environment.set('showId', shows[0].id); }",
            ],
        }),
    ]),

    folder('4. Seat map', 'Cached, versioned, and pushed live.', [
        request('Seat map', 'GET', '/api/shows/{{showId}}/seats', {
            description: 'All 300 seats grouped by row. `X-Cache-Hit` shows whether Redis answered. The `ETag` lets clients revalidate cheaply.',
            test: [
                "pm.environment.set('seatEtag', pm.response.headers.get('ETag'));",
                'const free = Object.values(pm.response.json().seats).flat().filter((s) => s.status === \'free\');',
                "pm.test('has free seats', () => pm.expect(free.length).to.be.above(1));",
                'const start = Math.floor(Math.random() * (free.length - 2));',
                "pm.environment.set('seatA', free[start].seatInstanceId);",
                "pm.environment.set('seatB', free[start + 1].seatInstanceId);",
            ],
        }),
        request('Seat map, revalidated', 'GET', '/api/shows/{{showId}}/seats', {
            headers: [{ key: 'If-None-Match', value: '{{seatEtag}}' }],
            description: 'Sends the ETag back. A 304 with an empty body means nothing changed.',
            expect: [200, 304],
        }),
    ]),

    folder('5. Booking flow', [
        'Runs a whole booking in order. Each request stores what the next one needs.',
        'If the customer already has a pending reservation, "Reserve seats" picks it up instead of failing.',
    ].join('\n'), [
        request('Reserve seats', 'POST', '/api/bookings/reserve', {
            auth: AS_CUSTOMER,
            headers: [{ key: 'Idempotency-Key', value: '{{idempotencyKey}}' }],
            pre: ["pm.environment.set('idempotencyKey', pm.variables.replaceIn('{{$guid}}'));"],
            body: `{
  "showId": {{showId}},
  "seatIds": [{{seatA}}, {{seatB}}]
}`,
            expect: [200, 409],
            description: 'Holds the seats for 10 minutes. All or nothing: if any seat is taken, none are held. Returns the amount in paise and the booking code.',
            test: [
                'const body = pm.response.json();',
                "if (pm.response.code === 200) { pm.environment.set('reservationId', body.reservationId); pm.environment.set('reservationAmount', body.amount); pm.environment.set('bookingCode', body.bookingCode); pm.environment.unset('paymentIntentId'); }",
                "if (body.code === 'PENDING_RESERVATION_EXISTS') { pm.environment.set('reservationId', body.pendingReservation.id); pm.environment.set('reservationAmount', body.pendingReservation.total_amount); }",
            ],
        }),
        request('Retry with the same Idempotency-Key', 'POST', '/api/bookings/reserve', {
            auth: AS_CUSTOMER,
            headers: [{ key: 'Idempotency-Key', value: '{{idempotencyKey}}' }],
            body: `{
  "showId": {{showId}},
  "seatIds": [{{seatA}}, {{seatB}}]
}`,
            expect: [200, 409],
            description: 'A network retry returns the original response rather than creating a second reservation. The same key with a different body returns 422.',
        }),
        request('Second reservation is refused', 'POST', '/api/bookings/reserve', {
            auth: AS_CUSTOMER,
            body: `{
  "showId": {{showId}},
  "seatIds": [{{seatB}}]
}`,
            expect: [409],
            description: 'One unfinished checkout per user, enforced by a partial unique index. The 409 includes the pending reservation so a UI can offer to resume it.',
        }),
        request('Pending reservation', 'GET', '/api/bookings/user/pending', { auth: AS_CUSTOMER }),
        request('Reservation details', 'GET', '/api/bookings/{{reservationId}}', {
            auth: AS_CUSTOMER,
            test: ["pm.environment.set('bookingCode', pm.response.json().reservation.booking_code);"],
        }),
    ]),

    folder('6. Payment', [
        'Two ways to pay.',
        '',
        '**Simulate a payment** needs no Stripe account: it sends a correctly signed webhook, using `stripeWebhookSecret` from the environment, which must match the server\'s `STRIPE_WEBHOOK_SECRET`.',
        '',
        '**Create payment intent** calls real Stripe, and needs Stripe test keys in `.env`.',
    ].join('\n'), [
        request('Stripe publishable key', 'GET', '/api/payments/config', {
            description: 'Safe to expose. The secret key never leaves the server.',
        }),
        request('Create payment intent', 'POST', '/api/payments/create-intent', {
            auth: AS_CUSTOMER,
            body: { reservationId: '{{reservationId}}' },
            expect: [200, 502, 503],
            description: 'Opens a Stripe PaymentIntent for the exact reservation amount. Refreshing reuses the same intent. 503 if Stripe keys are not configured, 502 if Stripe rejects the call.',
            test: [
                "if (pm.response.code === 200) { pm.environment.set('paymentIntentId', pm.response.json().paymentIntentId); }",
            ],
        }),
        request('Forged webhook is rejected', 'POST', '/api/payments/webhook', {
            expect: [400],
            headers: [{ key: 'Stripe-Signature', value: 't=1,v1=forged' }],
            body: WEBHOOK_EVENT,
            pre: [
                "pm.environment.set('webhookEventId', 'evt_forged');",
                "if (!pm.environment.get('paymentIntentId')) { pm.environment.set('paymentIntentId', 'pi_forged'); }",
            ],
            description: 'The security check that matters most: anyone can POST to this URL, so without a valid signature it does nothing.',
        }),
        request('Simulate a payment (signed webhook)', 'POST', '/api/payments/webhook', {
            pre: SIGN_WEBHOOK,
            body: WEBHOOK_EVENT,
            description: 'What Stripe sends after a successful payment. Confirms the booking, records the payment, and queues the confirmation email and reminder as jobs (see them in "List jobs"). Send it twice to see the duplicate being ignored.',
            test: [
                "pm.environment.set('lastWebhookBody', pm.request.body.raw);",
                "pm.test('received', () => pm.expect(pm.response.json().received).to.equal(true));",
            ],
        }),
        request('Verify payment (browser path)', 'POST', '/api/payments/verify', {
            auth: AS_CUSTOMER,
            body: { paymentIntentId: '{{paymentIntentId}}', reservationId: '{{reservationId}}' },
            expect: [200, 400, 402, 502, 503],
            description: 'What the frontend calls after Stripe checkout. The server asks Stripe directly and never trusts the browser. Needs a real paid intent: a simulated payment returns 400, 402 or 503 here, which is expected.',
        }),
        request('My bookings', 'GET', '/api/bookings/user/all', {
            auth: AS_CUSTOMER,
            description: 'Booking history. Cancelled and expired bookings keep their seats, because history reads from an immutable table.',
        }),
    ]),

    folder('7. Gate check-in (operator)', 'For gate staff. Check-in opens 30 minutes before a show and closes when it ends.', [
        request('Preview a booking', 'GET', '/api/operator/booking/{{bookingCode}}', {
            auth: AS_OPERATOR,
            description: 'Shows the booking without checking it in. Codes are case-insensitive.',
            test: [
                "if (pm.response.code === 200) { pm.environment.set('seatInstanceId', pm.response.json().booking.seats[0].id); }",
            ],
        }),
        request('Check in one seat', 'POST', '/api/operator/validate', {
            auth: AS_OPERATOR,
            body: `{
  "bookingCode": "{{bookingCode}}",
  "seatInstanceIds": [{{seatInstanceId}}]
}`,
            expect: [200, 400],
            description: 'Partial check-in for a group arriving separately. Returns `allowEntry`, plus a `reason` if refused, for example outside the check-in window.',
        }),
        request('Check in remaining seats', 'POST', '/api/operator/validate', {
            auth: AS_OPERATOR,
            body: { bookingCode: '{{bookingCode}}' },
            expect: [200, 400],
            description: 'Omit `seatInstanceIds` to admit everyone left. Scanning again returns `allowEntry: false`.',
        }),
    ]),

    folder('8. Cancelling', 'Creates a fresh hold, then cancels it.', [
        request('Find free seats', 'GET', '/api/shows/{{showId}}/seats', {
            test: [
                "const free = Object.values(pm.response.json().seats).flat().filter((s) => s.status === 'free');",
                "pm.environment.set('seatA', free[Math.floor(Math.random() * free.length)].seatInstanceId);",
            ],
        }),
        request('Reserve to cancel', 'POST', '/api/bookings/reserve', {
            auth: AS_CUSTOMER,
            body: `{
  "showId": {{showId}},
  "seatIds": [{{seatA}}]
}`,
            expect: [200, 409],
            test: [
                'const body = pm.response.json();',
                "pm.environment.set('cancelId', body.reservationId ?? body.pendingReservation?.id);",
            ],
        }),
        request('Cancel reservation', 'DELETE', '/api/bookings/{{cancelId}}', {
            auth: AS_CUSTOMER,
            description: 'Frees the seats immediately. Only pending reservations can be cancelled: a confirmed booking returns 409.',
        }),
    ]),

    folder('9. Errors and access control', 'Examples of each error shape. Every error has `success: false`, a stable `code` and a readable `error`.', [
        request('401 - no token', 'GET', '/api/auth/me', { expect: [401] }),
        request('401 - bad password', 'POST', '/api/auth/login', {
            body: { email: '{{customerEmail}}', password: 'definitely-wrong' },
            expect: [401],
            description: 'Same response for a wrong password and an unknown account, so it cannot reveal who has an account. Repeated failures return 429.',
        }),
        request('403 - customer calling an admin API', 'GET', '/api/admin/workers', { auth: AS_CUSTOMER, expect: [403] }),
        request('403 - customer calling the sync API', 'POST', '/api/movies/sync', { auth: AS_CUSTOMER, expect: [403] }),
        request('400 - validation error', 'POST', '/api/bookings/reserve', {
            auth: AS_CUSTOMER,
            body: { showId: 'abc', seatIds: [] },
            expect: [400],
        }),
        request('404 - unknown show', 'GET', '/api/shows/999999/seats', { expect: [404] }),
    ]),

    folder('10. Account', [
        'Current user, signup and account changes. Not part of a Collection Runner pass.',
        '',
        'Codes are delivered by email. With `MAIL_TRANSPORT=log` they appear in the server log instead. Paste the code into the `otp` environment variable.',
    ].join('\n'), [
        request('Current user', 'GET', '/api/auth/me', { auth: AS_CUSTOMER }),
        request('Signup - request code', 'POST', '/api/auth/signup/request-otp', {
            body: { email: '{{newUserEmail}}' },
            expect: [200, 409, 429],
            description: 'Sends a 6-digit code. 60-second resend cooldown. 409 if the email is already registered.',
        }),
        request('Signup - verify code', 'POST', '/api/auth/signup/verify', {
            body: { email: '{{newUserEmail}}', otp: '{{otp}}', name: 'New User', mobile: '9000000000', password: 'a-strong-password' },
            expect: [201, 400],
            description: 'Creates the account. Three wrong codes locks the address for 15 minutes.',
        }),
        request('Password reset - request code', 'POST', '/api/auth/password/reset/request', {
            body: { email: '{{customerEmail}}' },
            description: 'Same response whether or not the account exists.',
        }),
        request('Password reset - confirm', 'POST', '/api/auth/password/reset/confirm', {
            body: { email: '{{customerEmail}}', otp: '{{otp}}', newPassword: 'a-new-strong-password' },
            expect: [200, 400],
            description: 'Also revokes every existing token for the account.',
        }),
        request('Change email - request code', 'POST', '/api/auth/email/change/request', {
            auth: AS_CUSTOMER,
            body: { newEmail: '{{newUserEmail}}' },
            expect: [200, 409, 429],
        }),
        request('Change email - confirm', 'POST', '/api/auth/email/change/confirm', {
            auth: AS_CUSTOMER,
            body: { newEmail: '{{newUserEmail}}', otp: '{{otp}}' },
            expect: [200, 400],
        }),
        request('Logout (all devices)', 'POST', '/api/auth/logout', {
            auth: AS_CUSTOMER,
            description: 'Revokes every token for this user straight away. Sign in again afterwards.',
        }),
    ]),

    folder('11. Live seat updates (manual)', [
        'Open "Live seat stream" and leave it running, then reserve seats in another tab. Each change arrives as a `seats` event.',
        '',
        'This request never finishes, so keep it out of Collection Runner passes.',
    ].join('\n'), [
        request('Live seat stream (SSE)', 'GET', '/api/shows/{{showId}}/seats/stream', {
            headers: [{ key: 'Accept', value: 'text/event-stream' }],
            description: 'Server-Sent Events. Sends `ready` on connect, then `seats` events such as `{"showId":1,"seats":[{"id":42,"status":"held"}]}`. Changes on any API instance reach every instance through Redis Pub/Sub.',
        }),
    ]),
];

const collection = {
    info: {
        name: 'SeatSwift API',
        description: [
            'Movie booking API: seat holds, Stripe payments, gate check-in, and job monitoring.',
            '',
            '## Quick start',
            '1. Start the stack as the README describes, and seed it.',
            '2. Select the **SeatSwift Local** environment.',
            '3. Run folder **0. Start here - sign in**.',
            '4. Run folders 3 to 8 in order for a complete booking, then folder 1 to watch the jobs it created.',
            '',
            'Requests store ids and tokens in the environment as they go, so there is nothing to copy by hand.',
        ].join('\n'),
        schema: 'https://schema.getpostman.com/json/collection/v2.1.0/collection.json',
    },
    item: items,
};

const environment = {
    id: 'seatswift-local',
    name: 'SeatSwift Local',
    _postman_variable_scope: 'environment',
    values: [
        ['baseUrl', 'http://localhost:8080'],
        ['instanceUrl', 'http://localhost:3000'],
        ['customerEmail', 'customer@seatswift.com'],
        ['customerPassword', 'customer123'],
        ['operatorEmail', 'operator@seatswift.com'],
        ['operatorPassword', 'operator123'],
        ['adminEmail', 'admin@seatswift.com'],
        ['adminPassword', 'admin123'],
        ['stripeWebhookSecret', 'whsec_local_dev'],
        ['newUserEmail', 'new.user@example.test'],
        ['otp', '000000'],
    ].map(([key, value]) => ({ key, value, type: 'default', enabled: true })),
};

const write = (name, value) => writeFileSync(join(here, name), `${JSON.stringify(value, null, 2)}\n`);

write('SeatSwift.postman_collection.json', collection);
write('SeatSwift.local.postman_environment.json', environment);

const count = (list) => list.reduce((sum, entry) => sum + (entry.item ? count(entry.item) : 1), 0);
console.log(`Wrote ${count(items)} requests in ${items.length} folders`);
