package main

const (
	booking  = "./internal/booking"
	payments = "./internal/payment"
)

var removals = []removal{
	{
		name: "booking: seat row locks",
		file: "internal/booking/reserve.go", old: "\n		FOR UPDATE OF si`, r.ShowID", new: "`, r.ShowID",
		pkg: booking, run: "TestOneSeatHasOneWinner|TestOverlapping",
	},
	{
		name: "booking: seats locked in ID order",
		file: "internal/booking/reserve.go", old: "ORDER BY si.id\n		FOR UPDATE", new: "ORDER BY md5(si.id::text || random()::text)\n		FOR UPDATE",
		pkg: booking, run: "TestOverlapping",
	},
	{
		name: "booking: one pending reservation per user",
		file: "migrations/001_baseline.sql", old: "CREATE UNIQUE INDEX reservations_one_pending_per_user", new: "CREATE INDEX reservations_one_pending_per_user",
		pkg: booking, run: "TestOnePending",
	},
	{
		name: "booking: lapsed bookings released separately",
		file: "internal/booking/reserve.go", old: "		lapsed = append(lapsed, *seat.Holder)\n", new: "		_ = seat.Holder\n",
		pkg: booking, run: "TestExpiry|TestALapsed|TestReclaiming",
	},
	{
		name: "booking: young holds are never questioned",
		file: "internal/booking/holds.go", old: "age < h.cfg.StaleAfter", new: "age < 0",
		pkg: booking, run: "TestHoldsLeftBehind",
	},
	{
		name: "booking: stale holds are recovered",
		file: "internal/booking/holds.go", old: "	return len(keys) == len(blocked)\n", new: "	return false\n",
		pkg: booking, run: "TestHoldsLeftBehind",
	},
	{
		name: "booking: a release checks who owns the hold",
		file: "internal/booking/holds.go", old: "if owner and string.sub(owner, 1, string.len(ARGV[i])) == ARGV[i] then", new: "if owner then",
		pkg: booking, run: "TestReleasingALapsedHold",
	},
	{
		name: "booking: losers stay out of Postgres",
		file: "internal/booking/reserve.go", old: "if hold.blockedByUser(r.UserID) {", new: "if true {",
		pkg: booking, run: "TestLosersAreRejected",
	},
	{
		name: "booking: idempotency keys are tied to the request",
		file: "internal/booking/reserve.go", old: "err == nil && hash != r.hash()", new: "err == nil && hash == \"\"",
		pkg: booking, run: "TestIdempotency",
	},
	{
		name: "booking: a refused request gives its holds back",
		file: "internal/booking/reserve.go", old: "	if hold.newly > 0 {", new: "	if hold.newly > 1000 {",
		pkg: booking, run: "TestOnePending|TestIdempotency",
	},
	{
		name: "booking: changes invalidate the seat map",
		file: "internal/booking/booking.go", old: "				e.seats.InvalidateIn(ctx, pipe, show)\n", new: "",
		pkg: booking, run: "TestTheSeatMapFollows",
	},
	{
		name: "seat map: cached under the version read first",
		file: "internal/seatmap/seatmap.go", old: "	m := Map{Body: rendered, ETag: etag(rendered)}\n",
		new: "	m := Map{Body: rendered, ETag: etag(rendered)}\n	version = s.redis.Key(\"\")\n	s.redis.Try(ctx, \"\", func(ctx context.Context, rdb *redis.Client) (err error) {\n		version, err = rdb.Get(ctx, s.versionKey(show)).Result()\n		return err\n	})\n",
		pkg: "./internal/httpapi", run: "TestASlowReader",
	},
	{
		name: "seat map: concurrent misses share a query",
		file: "internal/seatmap/seatmap.go", old: `strconv.Itoa(show)+":"+version, func`, new: `rand.Text(), func`,
		pkg: "./internal/httpapi", run: "TestConcurrentMisses",
	},
	{
		name: "auth: the signing algorithm is pinned",
		file: "internal/auth/auth.go", old: "jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()})", new: "jwt.WithLeeway(0)",
		pkg: "./internal/httpapi", run: "TestTokens",
	},
	{
		name: "auth: logout reaches other instances",
		file: "internal/auth/auth.go", old: "	_ = s.redis.Publish(", new: "	_ = func(context.Context, string, []byte) error { return nil }(",
		pkg: "./internal/httpapi", run: "TestLogoutEnds",
	},
	{
		name: "postgres: a transaction outlives its caller",
		file: "internal/postgres/postgres.go", old: "	parent := context.WithoutCancel(ctx)\n	workCtx", new: "	parent := ctx\n	workCtx",
		pkg: "./internal/postgres", run: "TestTransactionSurvives",
	},
	{
		name: "postgres: the queue for connections is bounded",
		file: "internal/postgres/postgres.go", old: "db.admitted.Add(1) > db.limit", new: "db.admitted.Add(1) > 1<<40",
		pkg: "./internal/postgres", run: "TestAnExhausted",
	},
	{
		name: "breaker: late results are ignored",
		file: "internal/breaker/breaker.go", old: "	if generation != b.generation {\n		return\n	}\n", new: "	_ = generation\n",
		pkg: "./internal/breaker", run: "TestLateResults",
	},
	{
		name: "payment: webhooks must be signed",
		file: "internal/payment/payment.go", old: "	if err != nil {\n		s.metrics.Webhooks.WithLabelValues(\"rejected\")", new: "	if err != nil && json.Unmarshal(body, &event) != nil {\n		s.metrics.Webhooks.WithLabelValues(\"rejected\")",
		pkg: payments, run: "TestWebhookAuthenticity",
	},
	{
		name: "payment: the amount has to match",
		file: "internal/booking/confirm.go", old: "p.Amount == total && ", new: "",
		pkg: payments, run: "TestMoney",
	},
	{
		name: "payment: the reservation is locked while settling",
		file: "internal/booking/confirm.go", old: "WHERE r.id = $1 FOR UPDATE OF r`", new: "WHERE r.id = $1`",
		pkg: payments, run: "TestEverySettlement|TestPaymentRaces|TestRandom",
	},
	{
		name: "payment: an intent opened too late is closed",
		file: "internal/booking/confirm.go", old: "WHERE id = $1 AND status = 'pending'`, reservationID, intentID)", new: "WHERE id = $1`, reservationID, intentID)",
		pkg: payments, run: "TestAbandoned",
	},
	{
		name: "payment: the browser is not believed",
		file: "internal/payment/payment.go", old: "	if intent.Status != succeeded {", new: "	if intent.Status == \"\" {",
		pkg: payments, run: "TestBrowserCheckout",
	},
}
