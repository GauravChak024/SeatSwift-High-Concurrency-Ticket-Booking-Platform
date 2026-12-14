/**
 * Movie Detail Page Module
 * Handles movie details display and show selection
 */

import { movies } from '../api.js';
import { auth } from '../api.js';
import { showAlert, showAuthModal } from '../app.js';
import { formatDateLongIST, timeOfDayIST, todayIST } from '../utils/timezone.js';
import { esc, POSTER_PLACEHOLDER } from '../utils/html.js';

let currentMovie = null;
let selectedDate = null;

// Initialize page
document.addEventListener('DOMContentLoaded', async () => {
    const urlParams = new URLSearchParams(window.location.search);
    const movieId = urlParams.get('id');

    if (!movieId) {
        showAlert('Movie not found', 'error');
        window.location.href = 'index.html';
        return;
    }

    await loadMovieDetails(movieId);
    initializeDateSelector();
});

async function loadMovieDetails(movieId) {
    try {
        currentMovie = await movies.getById(movieId);

        if (!currentMovie) {
            throw new Error('Movie not found');
        }

        // Set backdrop
        if (currentMovie.backdropUrl) {
            const backdrop = document.querySelector('.hero-backdrop');
            backdrop.style.backgroundImage = `url(${currentMovie.backdropUrl})`;
        }

        // Set poster
        document.getElementById('movie-poster').src = currentMovie.posterUrl || POSTER_PLACEHOLDER;
        document.getElementById('movie-poster').alt = currentMovie.title;

        // Set title
        document.getElementById('movie-title').textContent = currentMovie.title;

        // Set meta info
        const runtime = currentMovie.runtime ? `${currentMovie.runtime} min` : 'N/A';
        document.getElementById('movie-runtime').textContent = runtime;

        const rating = currentMovie.rating ? `⭐ ${parseFloat(currentMovie.rating).toFixed(1)}/10` : 'Not rated';
        document.getElementById('movie-rating').textContent = rating;

        const releaseYear = currentMovie.releaseDate ? new Date(currentMovie.releaseDate).getFullYear() : '';
        document.getElementById('movie-release').textContent = releaseYear;

        // Set genres
        const genresContainer = document.getElementById('movie-genres');
        if (currentMovie.genres && currentMovie.genres.length > 0) {
            genresContainer.innerHTML = currentMovie.genres
                .map(genre => `<span class="genre-tag">${esc(genre.name)}</span>`)
                .join('');
        }

        // Set overview
        document.getElementById('movie-overview').textContent = currentMovie.overview;

    } catch (error) {
        console.error('Error loading movie details:', error);
        showAlert('Failed to load movie details', 'error');
    }
}

function initializeDateSelector() {
    const dateSelector = document.getElementById('date-selector');
    const today = new Date();
    const dayName = 'Today';
    const dateText = formatDateLongIST(today);
    const value = todayIST();

    // Only show today's date as per design doc (users can only book current day shows)
    dateSelector.innerHTML = `
        <div class="date-tab active" data-date="${value}">
            <span class="day-name">${dayName}</span>
            <span class="date-text">${dateText}</span>
        </div>
    `;

    // Set selected date to today
    selectedDate = value;

    // Load shows for today
    loadShows();
}

async function loadShows() {
    const container = document.getElementById('shows-container');
    container.innerHTML = '<div class="loading">Loading shows...</div>';

    try {
        const shows = await movies.getShows(currentMovie.id, selectedDate);

        if (shows.length === 0) {
            container.innerHTML = '<p class="text-center">No shows available for this date</p>';
            return;
        }

        // Fixed time slots as per design doc
        const currentTime = timeOfDayIST(new Date());

        const timeSlots = [
            { name: 'Morning Shows (08:00 - 12:00)', start: '08:00', end: '12:00' },
            { name: 'Afternoon Shows (12:00 - 16:00)', start: '12:00', end: '16:00' },
            { name: 'Evening Shows (16:00 - 20:00)', start: '16:00', end: '20:00' },
            { name: 'Night Shows (20:00 - 00:00)', start: '20:00', end: '23:59' }
        ];

        const groupedShows = timeSlots.map(slot => {
            const slotShows = shows.filter(show => {
                const showTime = timeOfDayIST(show.startTime);
                return showTime >= slot.start && showTime < slot.end;
            });

            // Check if time slot has passed
            const isPast = currentTime >= slot.end;

            return {
                ...slot,
                shows: slotShows,
                isPast
            };
        }).filter(slot => slot.shows.length > 0); // Only show slots with shows

        if (groupedShows.length === 0) {
            container.innerHTML = '<p class="text-center">No shows available for this date</p>';
            return;
        }

        container.innerHTML = groupedShows.map(slot => `
            <div class="time-slot-group ${slot.isPast ? 'past-slot' : ''}">
                <div class="time-slot-header">${slot.name}${slot.isPast ? ' (Passed)' : ''}</div>
                <div class="shows-grid">
                    ${slot.shows.map(show => createShowCard(show, slot.isPast)).join('')}
                </div>
            </div>
        `).join('');

        // Add click handlers only for non-past shows
        document.querySelectorAll('.show-card:not(.disabled)').forEach(card => {
            card.addEventListener('click', () => {
                const showId = card.dataset.showId;
                handleShowSelection(showId);
            });
        });

    } catch (error) {
        console.error('Error loading shows:', error);
        container.innerHTML = '<p class="text-center">Failed to load shows</p>';
        showAlert('Failed to load shows', 'error');
    }
}

function createShowCard(show, isPast = false) {
    const time = timeOfDayIST(show.startTime);
    const availablePercentage = (show.availableSeats / show.totalSeats) * 100;

    let seatsClass = 'seats-available';
    if (availablePercentage < 10) seatsClass += ' full';
    else if (availablePercentage < 30) seatsClass += ' low';

    const disabledClass = isPast ? 'disabled' : '';

    return `
        <div class="show-card ${disabledClass}" data-show-id="${show.id}">
            <div class="show-time">${time}</div>
            <div class="show-info">
                <span class="screen-name">${esc(show.screenName)}</span>
                <span class="${seatsClass}">${show.availableSeats} seats</span>
            </div>
        </div>
    `;
}

function handleShowSelection(showId) {
    // Navigate to seat selection (login check will happen at booking time)
    window.location.href = `seats.html?showId=${showId}`;
}
