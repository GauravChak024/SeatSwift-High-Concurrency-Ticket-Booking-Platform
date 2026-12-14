/**
 * Helpers for building HTML from data.
 */

/** Escapes text before it goes into an HTML string. Use for all dynamic values. */
export function esc(value) {
    return String(value ?? '').replace(/[&<>"']/g, (char) => ({
        '&': '&amp;',
        '<': '&lt;',
        '>': '&gt;',
        '"': '&quot;',
        "'": '&#39;',
    }[char]));
}

/** Inline placeholder, so a missing poster never depends on another service. */
export const POSTER_PLACEHOLDER = `data:image/svg+xml,${encodeURIComponent(
    `<svg xmlns="http://www.w3.org/2000/svg" width="300" height="450" viewBox="0 0 300 450">
        <defs><linearGradient id="g" x1="0" y1="0" x2="1" y2="1">
            <stop offset="0" stop-color="#2a2a3a"/><stop offset="1" stop-color="#14141c"/>
        </linearGradient></defs>
        <rect width="300" height="450" fill="url(#g)"/>
        <text x="150" y="235" font-size="64" text-anchor="middle">🎬</text>
    </svg>`,
)}`;
