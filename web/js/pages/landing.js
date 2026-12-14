/**
 * Landing Page Module
 * Handles movie grid display
 */

import { movies, auth } from '../api.js';
import { showAlert } from '../app.js';
import { esc, POSTER_PLACEHOLDER } from '../utils/html.js';
import { formatShowTimeIST } from '../utils/timezone.js';

document.addEventListener('DOMContentLoaded', loadMovies);

// Staff see when the line-up was last refreshed. It comes with the movie list.
function showLastSyncToStaff(lastSync) {
    const user = auth.getCurrentUser();
    if (!user || (user.role !== 'admin' && user.role !== 'operator')) return;

    document.getElementById('sync-text').textContent = lastSync
        ? `Last sync: ${formatShowTimeIST(lastSync)}`
        : 'No sync yet';
    document.getElementById('last-sync-info').style.display = 'flex';
}

async function loadMovies() {
    const grid = document.getElementById('movies-grid');

    try {
        const result = await movies.getAll();
        showLastSyncToStaff(result.lastSyncTime);

        // Only true before the very first sync: otherwise current movies are served.
        if (result.syncing) {
            grid.innerHTML = `
                <div style="text-align: center; padding: 60px 20px;">
                    <div style="font-size: 48px; margin-bottom: 20px;">🎬</div>
                    <h3 style="margin-bottom: 10px; color: var(--primary-color);">Fetching Latest Movies...</h3>
                    <p style="color: var(--text-secondary);">Please wait while we update our movie collection</p>
                    <div class="loading-spinner" style="margin: 30px auto;"></div>
                </div>
            `;
            setTimeout(loadMovies, 3000);
            return;
        }

        if (result.movies.length === 0) {
            grid.innerHTML = '<p class="text-center">No movies available</p>';
            return;
        }

        grid.innerHTML = result.movies.map(createMovieCard).join('');

        grid.querySelectorAll('.movie-poster').forEach((poster) => {
            poster.addEventListener('error', () => { poster.src = POSTER_PLACEHOLDER; }, { once: true });
        });

        grid.querySelectorAll('.movie-card').forEach((card) => {
            card.addEventListener('click', () => {
                window.location.href = `movie.html?id=${card.dataset.movieId}`;
            });
        });
    } catch (error) {
        console.error('Error loading movies:', error);
        grid.innerHTML = '<p class="text-center">Failed to load movies. Please try again later.</p>';
        showAlert('Failed to load movies', 'error');
    }
}

function createMovieCard(movie) {
    const runtime = movie.runtime ? `${movie.runtime} min` : 'N/A';

    return `
        <div class="movie-card" data-movie-id="${esc(movie.id)}">
            <img src="${esc(movie.posterUrl || POSTER_PLACEHOLDER)}" alt="${esc(movie.title)}" class="movie-poster">
            <div class="movie-info">
                <h3 class="movie-title">${esc(movie.title)}</h3>
                <div class="movie-meta">
                    <span class="movie-runtime">⏱️ ${esc(runtime)}</span>
                </div>
                <p class="movie-overview">${esc(movie.overview || 'No description available')}</p>
            </div>
        </div>
    `;
}
