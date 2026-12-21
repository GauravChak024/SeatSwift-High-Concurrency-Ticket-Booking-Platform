package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"seatswift/internal/config"
	"seatswift/internal/outbox"
	"seatswift/internal/postgres"
	"seatswift/internal/worker"
)

// States a service can be in. Off means it isn't set up here, which is normal in
// development and worth noticing in production.
const (
	Up   = "up"
	Down = "down"
	Off  = "off"
)

// Probes report on things this package has no connection to.
type Probes struct {
	// Stripe says whether calls to it are working, without making one.
	Stripe func() string
	// Streams counts browsers receiving live updates from this instance.
	Streams func() int
}

// Status is the health of the whole system, for the support page. Like About, it
// can be read without logging in, so errors are reported but not quoted: their
// text can hold host names and customers' addresses. Admins get that from
// /api/admin/workers.
type Status struct {
	Success   bool            `json:"success"`
	Status    string          `json:"status"` // ok, degraded or down.
	Problems  []string        `json:"problems"`
	CheckedAt time.Time       `json:"checkedAt"`
	Services  []ServiceHealth `json:"services"`
	// Workers and Jobs are nil if Postgres, where they are recorded, is down.
	Workers []WorkerView `json:"workers"`
	Jobs    []JobView    `json:"jobs"`
}

type ServiceHealth struct {
	Name      string   `json:"name"`
	State     string   `json:"state"`
	Detail    string   `json:"detail"`
	LatencyMs *float64 `json:"latencyMs,omitempty"`
	// LastAt is the last sign of life, where there is one, and LastWhat says of what.
	LastAt   *time.Time `json:"lastAt,omitempty"`
	LastWhat string     `json:"lastWhat,omitempty"`
}

type WorkerView struct {
	Name   string `json:"name"`
	Health string `json:"health"`
	// Continuous workers never stop, so they have no duration or next run.
	Continuous     bool            `json:"continuous"`
	EverySeconds   int             `json:"everySeconds"`
	LastRun        string          `json:"lastRun,omitempty"` // succeeded or failed.
	LastStartedAt  *time.Time      `json:"lastStartedAt,omitempty"`
	LastFinishedAt *time.Time      `json:"lastFinishedAt,omitempty"`
	LastDurationMs *int            `json:"lastDurationMs,omitempty"`
	LastResult     json.RawMessage `json:"lastResult,omitempty"`
	LastSuccessAt  *time.Time      `json:"lastSuccessAt,omitempty"`
	LastFailureAt  *time.Time      `json:"lastFailureAt,omitempty"`
	NextRunAt      *time.Time      `json:"nextRunAt,omitempty"`
	RunCount       int64           `json:"runCount"`
	FailureCount   int64           `json:"failureCount"`
	Instance       string          `json:"instance,omitempty"`
	Commit         *string         `json:"commit,omitempty"`
	Modified       bool            `json:"modified"`
}

type JobView struct {
	Type       string     `json:"type"`
	Due        int        `json:"due"`
	Scheduled  int        `json:"scheduled"`
	Running    int        `json:"running"`
	Retrying   int        `json:"retrying"`
	DoneToday  int        `json:"doneLast24h"`
	Dead       int        `json:"dead"`
	LastDoneAt *time.Time `json:"lastDoneAt"`
	LastDeadAt *time.Time `json:"lastDeadAt"`
	oldestDue  *time.Time
}

// workerTitles match the headings on the page.
var workerTitles = map[string]string{
	worker.Expiry: "Seat hold expiry", worker.Outbox: "Job queue", worker.Maintenance: "Maintenance",
}

// jobsLateAfter is how long a due job may wait before it counts as a problem.
const jobsLateAfter = 2 * time.Minute

// statusCache holds the last answer for a few seconds. Anyone can ask, and the
// answer takes a scan of the job table, so a crowd mustn't mean a crowd of scans.
type statusCache struct {
	mu     sync.Mutex
	at     time.Time
	answer Status

	// Reaching a mail server is slow, so that is checked less often still.
	mailAt    time.Time
	mailState ServiceHealth
}

// Status never fails. What can't be reached is the answer.
func (s *Service) Status(ctx context.Context) Status {
	s.status.mu.Lock()
	defer s.status.mu.Unlock()
	if time.Since(s.status.at) < s.cfg.StatusCacheTTL {
		return s.status.answer
	}

	// Shared with whoever asks next, so one visitor leaving can't spoil it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer cancel()
	s.status.answer = s.checkEverything(ctx)
	s.status.at = time.Now()
	return s.status.answer
}

func (s *Service) checkEverything(ctx context.Context) Status {
	var (
		database, redis, mail ServiceHealth
		stripe, movies        ServiceHealth
		workers               []WorkerStatus
		jobs                  []JobView
		webhookAt             *time.Time
		workersErr, jobsErr   error
	)
	var checks errgroup.Group
	checks.Go(func() error { database = s.checkDatabase(ctx); return nil })
	checks.Go(func() error { redis = checkPing(ctx, "redis", s.redis); return nil })
	checks.Go(func() error { mail = s.checkMail(ctx); return nil })
	checks.Go(func() error { movies = s.checkMovies(ctx); return nil })
	checks.Go(func() error { workers, workersErr = s.Workers(ctx); return nil })
	checks.Go(func() error { jobs, webhookAt, jobsErr = s.jobsByType(ctx); return nil })
	_ = checks.Wait()
	stripe = s.checkStripe(webhookAt)

	live := ServiceHealth{Name: "live", State: redis.State, Detail: fmt.Sprintf("%d browsers connected to this instance", s.probes.Streams())}
	if redis.State == Up {
		redis.Detail = "Seat holds, caching, live updates and rate limits"
	} else {
		redis.Detail = "Bookings still work, only slower. Signup and password reset don't"
		live.Detail = "Seat changes from other instances arrive late"
	}

	now := time.Now().UTC()
	status := Status{
		Success: true, CheckedAt: now, Problems: []string{},
		Services: []ServiceHealth{database, redis, live, stripe, mail, movies},
	}
	if workersErr == nil {
		status.Workers = s.workerViews(workers)
	}
	if jobsErr == nil {
		status.Jobs = jobs
	}
	status.judge(now, s.cfg.IsProduction())
	return status
}

// judge decides the headline, and lists what someone should look at.
func (s *Status) judge(now time.Time, production bool) {
	add := func(format string, args ...any) { s.Problems = append(s.Problems, fmt.Sprintf(format, args...)) }

	databaseDown := false
	for _, service := range s.Services {
		// Writing emails to the log is handy in development. In production it means
		// customers are waiting for tickets that never come.
		if production && service.Name == "email" && service.State == Off {
			add("Emails are not being sent")
		}
		if service.State != Down {
			continue
		}
		switch service.Name {
		case "postgres":
			databaseDown = true
			add("Postgres is not answering. Nothing can be booked")
		case "redis":
			add("Redis is not answering. Bookings still work, only slower")
		case "stripe":
			add("Calls to Stripe are failing. Payments can't be started")
		case "email":
			add("The mail server can't be reached. Emails will be retried")
		case "movies":
			add("The movie line-up is overdue for a refresh")
		}
	}

	for _, w := range s.Workers {
		switch title := workerTitles[w.Name]; w.Health {
		case "failing":
			add("%s: the last run failed", title)
		case "stale":
			add("%s has stopped reporting. Its worker may not be running", title)
		case "never_run":
			add("%s has never run", title)
		}
	}
	dead, late := 0, 0
	for _, j := range s.Jobs {
		dead += j.Dead
		if j.oldestDue != nil && now.Sub(*j.oldestDue) > jobsLateAfter {
			late += j.Due
		}
	}
	if dead > 0 {
		add("%s used up every retry and won't run again without help", jobCount(dead))
	}
	if late > 0 {
		add("%s should have run by now", jobCount(late))
	}

	switch {
	case databaseDown:
		s.Status = "down"
	case len(s.Problems) > 0:
		s.Status = "degraded"
	default:
		s.Status = "ok"
	}
}

func checkPing(ctx context.Context, name string, p Pinger) ServiceHealth {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	started := time.Now()
	if p.Ping(ctx) != nil {
		return ServiceHealth{Name: name, State: Down}
	}
	ms := float64(time.Since(started).Microseconds()) / 1000
	return ServiceHealth{Name: name, State: Up, LatencyMs: &ms}
}

func (s *Service) checkDatabase(ctx context.Context) ServiceHealth {
	h := checkPing(ctx, "postgres", s.db)
	if h.State == Up {
		inUse, _, limit, queued := s.db.Stats()
		h.Detail = fmt.Sprintf("%d of %d connections in use on this instance, %d requests waiting", inUse, limit, queued)
	} else {
		h.Detail = "The source of truth for every booking"
	}
	return h
}

// checkStripe reports how recent calls went. It doesn't make one: that would let
// anyone who opens the page spend our request allowance.
func (s *Service) checkStripe(webhookAt *time.Time) ServiceHealth {
	h := ServiceHealth{Name: "stripe", State: s.probes.Stripe(), LastAt: webhookAt, LastWhat: "Last webhook"}
	switch h.State {
	case Off:
		h.Detail = "No key set, so card payments are off"
	case Down:
		h.Detail = "Recent calls failed. Trying again every few seconds"
	default:
		h.Detail = "No recent failures"
	}
	if s.cfg.Payment.WebhookSecret == "" {
		h.Detail += ". No webhook secret, so webhooks are refused"
	}
	return h
}

func (s *Service) checkMail(ctx context.Context) ServiceHealth {
	if s.cfg.Mail.Transport != config.MailSMTP {
		return ServiceHealth{Name: "email", State: Off, Detail: "Written to the server log instead of being sent"}
	}
	if time.Since(s.status.mailAt) < time.Minute {
		return s.status.mailState
	}

	h := ServiceHealth{Name: "email", State: Up, Detail: "The mail server accepts connections"}
	started := time.Now()
	dialer := net.Dialer{Timeout: 3 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(s.cfg.Mail.Host, strconv.Itoa(s.cfg.Mail.Port)))
	if err != nil {
		h.State, h.Detail = Down, "The mail server can't be reached"
	} else {
		conn.Close()
		ms := float64(time.Since(started).Microseconds()) / 1000
		h.LatencyMs = &ms
	}
	s.status.mailState, s.status.mailAt = h, time.Now()
	return h
}

func (s *Service) checkMovies(ctx context.Context) ServiceHealth {
	h := ServiceHealth{Name: "movies", State: Off, Detail: "No TMDb key, so the line-up stays as it is", LastWhat: "Last refresh"}
	last, err := s.catalog.LastSync(ctx)
	h.LastAt = last
	if !s.catalog.Configured() {
		return h
	}
	every := s.cfg.Catalog.RefreshEvery
	h.State, h.Detail = Up, fmt.Sprintf("Refreshed from TMDb every %d days", int(every.Hours()/24))
	// A day of grace: maintenance tries every hour, and TMDb has bad hours.
	if err == nil && last != nil && time.Since(*last) > every+24*time.Hour {
		h.State = Down
	}
	return h
}

func (s *Service) workerViews(workers []WorkerStatus) []WorkerView {
	views := make([]WorkerView, 0, len(workers))
	for _, w := range workers {
		v := WorkerView{
			Name: w.Name, Health: w.Health, Continuous: w.Name == worker.Outbox, EverySeconds: w.IntervalSeconds,
			LastStartedAt: w.LastStartedAt, LastFinishedAt: w.LastFinishedAt, LastDurationMs: w.LastDurationMs,
			LastResult: w.LastResult, LastSuccessAt: w.LastSuccessAt, LastFailureAt: w.LastFailureAt,
			NextRunAt: w.NextRunAt, RunCount: w.RunCount, FailureCount: w.FailureCount,
			Commit: w.Commit, Modified: w.Modified,
		}
		if v.EverySeconds == 0 {
			v.EverySeconds = int(worker.Interval(s.cfg.Worker, w.Name).Seconds())
		}
		if w.LastFinishedAt != nil {
			v.LastRun, v.Instance = "succeeded", instanceID(w.Instance)
			if w.LastError != nil {
				v.LastRun = "failed"
			}
		}
		if v.Continuous {
			v.LastDurationMs, v.NextRunAt = nil, nil
		}
		views = append(views, v)
	}
	return views
}

func (s *Service) jobsByType(ctx context.Context) (views []JobView, webhookAt *time.Time, err error) {
	found := map[string]JobView{}
	err = s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		var batch pgx.Batch
		batch.Queue(`
			SELECT type,
			       count(*) FILTER (WHERE status = 'pending' AND available_at <= now()),
			       count(*) FILTER (WHERE status = 'pending' AND available_at > now() AND attempts = 0),
			       count(*) FILTER (WHERE status = 'processing'),
			       count(*) FILTER (WHERE status = 'pending' AND available_at > now() AND attempts > 0),
			       count(*) FILTER (WHERE status = 'done' AND finished_at > now() - interval '24 hours'),
			       count(*) FILTER (WHERE status = 'dead'),
			       max(finished_at) FILTER (WHERE status = 'done'),
			       max(finished_at) FILTER (WHERE status = 'dead'),
			       min(available_at) FILTER (WHERE status = 'pending' AND available_at <= now())
			FROM outbox_jobs GROUP BY type`).Query(func(rows pgx.Rows) error {
			var j JobView
			_, err := pgx.ForEachRow(rows, []any{
				&j.Type, &j.Due, &j.Scheduled, &j.Running, &j.Retrying, &j.DoneToday, &j.Dead,
				&j.LastDoneAt, &j.LastDeadAt, &j.oldestDue,
			}, func() error { found[j.Type] = j; return nil })
			return err
		})
		batch.Queue("SELECT max(received_at) FROM processed_webhook_events").
			QueryRow(func(row pgx.Row) error { return row.Scan(&webhookAt) })
		return q.SendBatch(ctx, &batch).Close()
	})
	if err != nil {
		return nil, nil, err
	}

	// Every known type is listed, so one that never ran is visible too.
	for _, kind := range outbox.Types {
		j := found[kind]
		j.Type = kind
		views = append(views, j)
		delete(found, kind)
	}
	for _, j := range found {
		views = append(views, j)
	}
	return views, webhookAt, nil
}

func jobCount(n int) string {
	if n == 1 {
		return "1 job"
	}
	return fmt.Sprintf("%d jobs", n)
}
