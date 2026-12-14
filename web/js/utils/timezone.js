/**
 * Dates as the cinema sees them. The API sends UTC, and every time is shown in
 * IST whatever timezone the browser is in.
 */

const IST = 'Asia/Kolkata';

export function formatIST(date, options = {}) {
    return new Date(date).toLocaleString('en-IN', { timeZone: IST, ...options });
}

/** e.g. "05 Nov 2026, 08:00 pm" */
export function formatShowTimeIST(date) {
    return formatIST(date, {
        day: '2-digit', month: 'short', year: 'numeric', hour: '2-digit', minute: '2-digit', hour12: true,
    });
}

/** 24-hour "HH:MM". */
export function timeOfDayIST(date) {
    return new Date(date).toLocaleTimeString('en-GB', { timeZone: IST, hour: '2-digit', minute: '2-digit', hour12: false });
}

/** YYYY-MM-DD for today. */
export function todayIST() {
    return new Date().toLocaleDateString('en-CA', { timeZone: IST });
}

/** e.g. "08:00 pm" */
export function formatTimeIST(date) {
    return formatIST(date, { hour: '2-digit', minute: '2-digit', hour12: true });
}

/** e.g. "Sat, 7 Dec 2025" */
export function formatDateLongIST(date) {
    return formatIST(date, { weekday: 'short', day: 'numeric', month: 'short', year: 'numeric' });
}

export function isPast(date) {
    return new Date(date) < new Date();
}

/** Countdown to a deadline, e.g. "4:35". */
export function formatTimeRemaining(deadline) {
    const left = new Date(deadline) - new Date();
    if (left <= 0) return '0:00';
    const minutes = Math.floor(left / 60000);
    const seconds = Math.floor((left % 60000) / 1000);
    return `${minutes}:${String(seconds).padStart(2, '0')}`;
}
