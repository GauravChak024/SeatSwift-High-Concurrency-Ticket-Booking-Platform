/**
 * System status page. Read-only: it asks the API how things are and shows it.
 *
 * /api/status covers services, workers and jobs, and is refreshed while the page is
 * open. /api/version says what code one instance runs. nginx picks an instance for
 * each request, so that is asked several times and the answers are grouped: during
 * a deploy, two instances can be on different code.
 */

import { API_BASE_URL, auth } from '../api.js';
import { formatIST } from '../utils/timezone.js';
import { esc } from '../utils/html.js';

const REFRESH_MS = 15000;
const VERSION_QUESTIONS = 8;

const SERVICES = {
    postgres: 'Postgres',
    redis: 'Redis',
    live: 'Live seat updates',
    stripe: 'Stripe payments',
    email: 'Email',
    movies: 'Movie data (TMDb)',
};

const WORKERS = {
    expiry: ['Seat hold expiry', 'Frees seats when a checkout runs out of time.'],
    outbox: ['Job queue', 'Sends emails, makes refunds and closes abandoned payments.'],
    maintenance: ['Maintenance', 'Clears old records, refreshes movies and adds new shows.'],
};

const JOBS = {
    'booking.confirmation_email': 'Booking confirmation email',
    'booking.reminder_email': 'Show reminder email',
    'booking.refund_email': 'Refund email',
    'payment.refund': 'Refund through Stripe',
    'payment.cancel_intent': 'Close abandoned payment',
};

const el = (id) => document.getElementById(id);
const plural = (n, one, many = `${one}s`) => `${n} ${n === 1 ? one : many}`;

const absolute = (time) => `${formatIST(time, {
    day: 'numeric', month: 'short', year: 'numeric', hour: '2-digit', minute: '2-digit', second: '2-digit',
})} IST`;

function span(seconds) {
    if (seconds < 60) return plural(Math.round(seconds), 'second');
    if (seconds < 3600) return plural(Math.round(seconds / 60), 'minute');
    if (seconds < 86400) return plural(Math.round(seconds / 3600), 'hour');
    return plural(Math.round(seconds / 86400), 'day');
}

/** "2 minutes ago" by the server's clock, with the exact time on hover. */
function relative(time, now) {
    if (!time) return 'Never';
    const seconds = (new Date(now) - new Date(time)) / 1000;
    let words = 'just now';
    if (seconds >= 1) words = `${span(seconds)} ago`;
    if (seconds <= -1) words = `in ${span(-seconds)}`;
    return `<time datetime="${esc(time)}" title="${esc(absolute(time))}">${words}</time>`;
}

/** "hour" or "15 seconds", to follow the word "every". */
const interval = (seconds) => span(seconds).replace(/^1 /, '');

const tag = (words, kind) => `<span class="is-${kind}">${words}</span>`;
const count = (n, kind) => (n > 0 && kind ? tag(n, kind) : String(n));
const pairs = (list) => list.map(([name, value]) => `<dt>${name}</dt><dd>${value}</dd>`).join('');

const commitOf = ({ commit, modified }) => (commit
    ? `<code>${esc(commit.slice(0, 7))}</code>${modified ? ' + changes' : ''}`
    : 'Unknown');

function duration(ms) {
    if (ms == null) return 'Unknown';
    return ms < 1000 ? `${ms} ms` : `${(ms / 1000).toFixed(1)} s`;
}

// --- Status -----------------------------------------------------------------

function showHeadline({ status, problems }) {
    const words = {
        ok: 'Everything is working',
        degraded: 'Working, with something to look at',
        down: 'Not working',
    }[status];
    el('support-headline').className = `support-headline is-${esc(status)}`;
    el('support-headline').innerHTML = `<strong>${words}</strong>${problems.length > 0
        ? `<ul>${problems.map((problem) => `<li>${esc(problem)}.</li>`).join('')}</ul>` : ''}`;
}

function showServices({ services, checkedAt }) {
    const states = { up: tag('Up', 'good'), down: tag('Down', 'bad'), off: tag('Not set up', 'warn') };
    el('support-services').innerHTML = services.map((s) => `
        <tr>
            <td>${esc(SERVICES[s.name] ?? s.name)}</td>
            <td>${states[s.state] ?? esc(s.state)}</td>
            <td>${s.latencyMs == null ? '–' : `${s.latencyMs.toFixed(1)} ms`}</td>
            <td class="is-wide">${esc(s.detail)}.${s.lastAt ? ` ${esc(s.lastWhat)} ${relative(s.lastAt, checkedAt)}.` : ''}</td>
        </tr>`).join('');
}

/** Says what a run did, in words. */
function outcome(name, result) {
    if (!result) return '';
    if (name === 'expiry') {
        return result.expired > 0
            ? `freed ${plural(result.seatsReleased, 'seat')} from ${plural(result.expired, 'checkout')}` : 'nothing to free';
    }
    if (name === 'outbox') {
        return result.jobsClaimed > 0 ? `picked up ${plural(result.jobsClaimed, 'job')}` : 'no jobs waiting';
    }
    if (result.skipped) return 'another instance was already doing it';
    return result.showsCreated > 0 ? `added ${plural(result.showsCreated, 'show')}` : 'nothing to add';
}

function workerCard(worker, now, errors) {
    const [title, purpose] = WORKERS[worker.name] ?? [worker.name, ''];
    const health = {
        healthy: tag('Healthy', 'good'),
        failing: tag('Failing', 'bad'),
        stale: tag('Not reporting', 'bad'),
        never_run: tag('Never run', 'warn'),
    }[worker.health];

    const did = outcome(worker.name, worker.lastResult);
    const last = {
        succeeded: `${tag('Succeeded', 'good')}${did ? `, ${did}` : ''}`,
        failed: tag('Failed', 'bad'),
    }[worker.lastRun] ?? 'None yet';

    const schedule = worker.continuous
        ? `Always on, looks every ${interval(worker.everySeconds)}`
        : `Every ${interval(worker.everySeconds)}`;
    const error = worker.lastRun === 'failed' ? errors[worker.name] : null;

    return `
        <article class="support-card">
            <header><h4>${esc(title)}</h4>${health ?? ''}</header>
            <p class="support-muted">${esc(purpose)}</p>
            <dl>${pairs([
        ['Schedule', schedule],
        [worker.continuous ? 'Last report' : 'Last started', relative(worker.lastStartedAt, now)],
        ...(worker.continuous ? [] : [['Ran for', worker.lastRun ? duration(worker.lastDurationMs) : '–']]),
        ['Last result', last],
        ...(worker.continuous ? [] : [['Next run', worker.nextRunAt ? relative(worker.nextRunAt, now) : '–']]),
        ['Last failure', relative(worker.lastFailureAt, now)],
        ['Runs', `${worker.runCount.toLocaleString('en-IN')}, ${count(worker.failureCount, 'warn')} failed`],
        ['Commit', commitOf(worker)],
    ])}</dl>
            ${error ? `<p class="support-error">${esc(error)}</p>` : ''}
        </article>`;
}

function showWorkers({ workers, checkedAt }, errors) {
    el('support-workers').innerHTML = workers
        ? workers.map((worker) => workerCard(worker, checkedAt, errors)).join('')
        : '<p class="support-muted">Unknown while Postgres is down, because that is where runs are recorded.</p>';
}

function showJobs({ jobs, checkedAt }) {
    el('support-jobs').innerHTML = jobs
        ? jobs.map((job) => `
            <tr>
                <td>${esc(JOBS[job.type] ?? job.type)}</td>
                <td>${relative(job.lastDoneAt, checkedAt)}</td>
                <td>${job.doneLast24h}</td>
                <td>${job.due}</td>
                <td>${job.running}</td>
                <td>${job.scheduled}</td>
                <td>${count(job.retrying, 'warn')}</td>
                <td>${count(job.dead, 'bad')}</td>
            </tr>`).join('')
        : '<tr><td colspan="8">Unknown while Postgres is down, because the queue is in it.</td></tr>';
}

/** The text of errors is only for admins: it can name servers and customers. */
async function workerErrors(status) {
    const failed = status.workers?.some(({ lastRun }) => lastRun === 'failed');
    if (!failed || auth.getCurrentUser()?.role !== 'admin') return {};
    try {
        const response = await fetch(`${API_BASE_URL}/admin/workers`, {
            headers: { Authorization: `Bearer ${localStorage.getItem('authToken')}` },
        });
        const { workers = [] } = await response.json();
        return Object.fromEntries(workers.map(({ name, lastError }) => [name, lastError]));
    } catch {
        return {};
    }
}

async function getJSON(path) {
    const response = await fetch(`${API_BASE_URL}${path}`, { cache: 'no-store' });
    if (!response.ok) throw new Error(`The API answered ${response.status}`);
    return response.json();
}

let workerBuild = null;

async function refreshStatus() {
    try {
        const status = await getJSON('/status');
        const errors = await workerErrors(status);
        showHeadline(status);
        showServices(status);
        showWorkers(status, errors);
        showJobs(status);
        workerBuild = status.workers?.find(({ commit }) => commit) ?? null;
        el('support-checked').textContent = `Checked ${absolute(status.checkedAt)}, again every ${REFRESH_MS / 1000} seconds`;
    } catch (error) {
        showHeadline({ status: 'down', problems: [`The API could not be reached. ${error.message}`] });
        el('support-checked').textContent = `Trying again every ${REFRESH_MS / 1000} seconds. Anything below is from the last answer`;
    }
}

// --- Running code -------------------------------------------------------------

function showVersions(instances) {
    const [{ build, environment, schema }] = instances;
    const notices = [];

    const builds = new Set(instances.map(({ build: b }) => `${b.commit}:${b.modified}:${b.builtAt}`));
    if (builds.size > 1) {
        notices.push('The API servers are not all running the same build. That is normal for a moment during a deploy, and a problem if it stays. The details below are from the first one.');
    }
    if (workerBuild && build.commit && (workerBuild.commit !== build.commit || workerBuild.modified !== build.modified)) {
        notices.push(`The workers last ran from a different build, ${workerBuild.commit.slice(0, 7)}${workerBuild.modified ? ' + changes' : ''}.`);
    }
    if (build.modified) {
        notices.push('This build contains changes that were not committed, so the commit below is only the starting point.');
    }
    if (!build.commit) {
        notices.push('This build does not know its commit. That happens with "go run", or when it was built without the git history.');
    }
    el('support-notices').innerHTML = notices.map((text) => `<p class="support-notice">${esc(text)}</p>`).join('');

    el('support-build').innerHTML = pairs([
        ['Version', build.version ? esc(build.version) : 'Not tagged'],
        ['Commit', build.commit ? `<code>${esc(build.commit)}</code>` : 'Unknown'],
        ['Committed', build.committedAt ? esc(absolute(build.committedAt)) : 'Unknown'],
        ['Built', build.builtAt ? esc(absolute(build.builtAt)) : 'Unknown'],
        ['Environment', esc(environment)],
        ['Schema', schema ? `<code>${esc(schema)}</code>` : 'Unknown'],
    ]);

    const state = (value) => (value === 'up' ? tag('Yes', 'good') : tag('No', 'bad'));
    const commits = new Set(instances.map((i) => i.build.commit));
    const healthy = instances.every((i) => i.database === 'up' && i.redis === 'up');
    const copies = instances.length === 1 ? '1 copy answered' : `${instances.length} copies answered`;
    el('support-instances-summary').innerHTML = [
        commits.size === 1
            ? `${copies}, all running ${commitOf(instances[0].build)}`
            : `${copies}, ${tag('on different code', 'bad')}`,
        healthy ? 'and all of them reach Postgres and Redis.' : `and ${tag('at least one cannot reach Postgres or Redis', 'bad')}.`,
    ].join(', ');

    el('support-instances').innerHTML = instances.map((i) => `
        <tr>
            <td><code>${esc(i.instance)}</code></td>
            <td>${commitOf(i.build)}</td>
            <td>${relative(i.startedAt, i.now)}</td>
            <td>${state(i.database)}</td>
            <td>${state(i.redis)}</td>
        </tr>`).join('');
}

async function refreshVersions() {
    const answers = await Promise.allSettled(Array.from({ length: VERSION_QUESTIONS }, () => getJSON('/version')));
    const byInstance = new Map(answers
        .filter(({ status }) => status === 'fulfilled')
        .map(({ value }) => [value.instance, value]));
    if (byInstance.size > 0) {
        showVersions([...byInstance.values()].sort((a, b) => a.instance.localeCompare(b.instance)));
    }
}

async function refresh() {
    await refreshStatus();
    await refreshVersions();
}

// Waits for one round to finish before starting the next, and rests while hidden.
async function keepRefreshing() {
    if (!document.hidden) await refresh();
    setTimeout(keepRefreshing, REFRESH_MS);
}

await refresh();
setTimeout(keepRefreshing, REFRESH_MS);
