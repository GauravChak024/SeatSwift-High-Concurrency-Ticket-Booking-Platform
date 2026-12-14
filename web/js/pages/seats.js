/**
 * Seat Selection Page Module
 *
 * Seat changes arrive live over Server-Sent Events. The browser reconnects by
 * itself if the stream drops, and a slow ETag check keeps the map right even if
 * events are missed. The server has the final say on every reservation.
 */

import { shows, movies, auth, bookings, API_BASE_URL } from '../api.js';
import { showAlert, showAuthModal } from '../app.js';
import { formatTimeIST, formatDateLongIST, formatShowTimeIST } from '../utils/timezone.js';
import { esc } from '../utils/html.js';

const TAX_RATE = 0.05;
const MAX_SEATS = 10;
const RESYNC_INTERVAL_MS = 30000;

let currentShow = null;
let currentSeats = [];
let selectedSeats = [];
let currentETag = null;
let liveEvents = null;
let resyncTimer = null;

document.addEventListener('DOMContentLoaded', async () => {
    const showId = new URLSearchParams(window.location.search).get('showId');

    if (!showId) {
        showAlert('Invalid show', 'error');
        window.location.href = 'index.html';
        return;
    }

    await loadShowAndSeats(showId);
    initializeProceedButton();
    connectLiveUpdates(showId);
});

window.addEventListener('beforeunload', () => {
    liveEvents?.close();
    clearInterval(resyncTimer);
});

async function loadShowAndSeats(showId) {
    try {
        const seatData = await shows.getSeats(showId);
        currentETag = seatData.etag;

        currentShow = {
            id: seatData.show.id,
            movieId: seatData.show.movie.id,
            screenName: seatData.show.screen.name,
            startTime: seatData.show.startAt,
        };
        currentSeats = seatData.seats;

        document.getElementById('movie-title').textContent = seatData.show.movie.title;
        document.getElementById('show-time').textContent =
            `${formatDateLongIST(currentShow.startTime)} • ${formatTimeIST(currentShow.startTime)}`;
        document.getElementById('screen-name').textContent = currentShow.screenName;

        renderSeatMap();

        // The poster and synopsis aren't needed to book, so this can't block the map.
        movies.getById(currentShow.movieId).catch(() => null);
    } catch (error) {
        console.error('Error loading show and seats:', error);
        showAlert('Failed to load show information', 'error');
    }
}

function setLiveStatus(connected) {
    const status = document.getElementById('live-status');
    if (!status) return;
    status.textContent = connected ? '● Live' : '○ Reconnecting…';
    status.dataset.connected = String(connected);
}

function connectLiveUpdates(showId) {
    liveEvents = new EventSource(`${API_BASE_URL}/shows/${showId}/seats/stream`);

    // Also fires after a reconnect, when anything missed needs catching up.
    liveEvents.addEventListener('ready', () => {
        setLiveStatus(true);
        resync(showId);
    });
    liveEvents.addEventListener('seats', (event) => {
        applySeatChanges(JSON.parse(event.data).seats);
    });
    liveEvents.addEventListener('error', () => setLiveStatus(false));

    resyncTimer = setInterval(() => resync(showId), RESYNC_INTERVAL_MS);
}

async function resync(showId) {
    try {
        const latest = await shows.getSeatsIfChanged(showId, currentETag);
        if (!latest) return;

        currentETag = latest.etag;
        currentSeats = latest.seats;
        applySeatChanges(latest.seats.map(({ id, status }) => ({ id, status })));
    } catch (error) {
        console.error('Error refreshing seat map:', error);
    }
}

function applySeatChanges(changes) {
    const lost = [];

    for (const { id, status } of changes) {
        const seatDiv = document.querySelector(`[data-seat-id="${Number(id)}"]`);
        if (!seatDiv) continue;

        const taken = status !== 'free';
        seatDiv.classList.toggle('booked', taken);

        if (taken && seatDiv.classList.contains('selected')) {
            seatDiv.classList.remove('selected');
            selectedSeats = selectedSeats.filter((seat) => seat.id !== seatDiv.dataset.seatId);
            lost.push(seatDiv.dataset.seatCode);
        }
    }

    if (lost.length > 0) {
        updateBookingSummary();
        showAlert(`${lost.join(', ')} just got taken by someone else`, 'warning');
    }
}

function renderSeatMap() {
    const seatMapContainer = document.getElementById('seat-map');

    const seatsByRow = {};
    for (const seat of currentSeats) {
        (seatsByRow[seat.row] ??= []).push(seat);
    }

    seatMapContainer.innerHTML = '';

    for (let row = 1; row <= 15; row += 1) {
        const rowLetter = String.fromCharCode(64 + row);

        let tierClass = 'tier-1';
        if (row >= 6 && row <= 10) tierClass = 'tier-2';
        if (row >= 11) tierClass = 'tier-3';

        const rowDiv = document.createElement('div');
        rowDiv.className = `seat-row ${tierClass}`;

        const label = document.createElement('div');
        label.className = 'row-label';
        label.textContent = rowLetter;
        rowDiv.appendChild(label);

        const seatsContainer = document.createElement('div');
        seatsContainer.className = 'seats-container';

        for (const seat of (seatsByRow[row] ?? []).sort((a, b) => a.col - b.col)) {
            const seatDiv = document.createElement('div');
            seatDiv.className = 'seat';
            seatDiv.dataset.seatId = seat.id;
            seatDiv.dataset.seatCode = seat.seatCode;
            seatDiv.dataset.price = seat.price / 100;
            seatDiv.title = `${seat.seatCode} • ₹${seat.price / 100}`;
            seatDiv.classList.toggle('booked', seat.status !== 'free');
            seatDiv.addEventListener('click', () => handleSeatClick(seatDiv));
            seatsContainer.appendChild(seatDiv);
        }

        rowDiv.appendChild(seatsContainer);
        seatMapContainer.appendChild(rowDiv);
    }
}

function handleSeatClick(seatDiv) {
    if (seatDiv.classList.contains('booked')) return;

    const seatId = seatDiv.dataset.seatId;

    if (seatDiv.classList.contains('selected')) {
        seatDiv.classList.remove('selected');
        selectedSeats = selectedSeats.filter((seat) => seat.id !== seatId);
    } else {
        if (selectedSeats.length >= MAX_SEATS) {
            showAlert(`Maximum ${MAX_SEATS} seats can be selected per transaction`, 'warning');
            return;
        }
        seatDiv.classList.add('selected');
        selectedSeats.push({
            id: seatId,
            seatCode: seatDiv.dataset.seatCode,
            price: Number(seatDiv.dataset.price),
        });
    }

    updateBookingSummary();
}

function updateBookingSummary() {
    document.getElementById('selected-seats-display').textContent = selectedSeats.length === 0
        ? 'None'
        : selectedSeats.map((seat) => seat.seatCode).sort().join(', ');

    const ticketPrice = selectedSeats.reduce((sum, seat) => sum + seat.price, 0);
    const taxAmount = Math.round(ticketPrice * TAX_RATE);

    document.getElementById('ticket-price').textContent = `₹${ticketPrice}`;
    document.getElementById('tax-amount').textContent = `₹${taxAmount}`;
    document.getElementById('total-amount').textContent = `₹${ticketPrice + taxAmount}`;
    document.getElementById('proceed-btn').disabled = selectedSeats.length === 0;
}

async function submitReservation() {
    try {
        const reservation = await bookings.createReservation(
            currentShow.id,
            selectedSeats.map((seat) => seat.id),
        );
        window.location.href = reservation.paymentUrl;
    } catch (error) {
        console.error('Error creating reservation:', error);

        if (error.response?.code === 'PENDING_RESERVATION_EXISTS') {
            showPendingReservationModal(error.response.pendingReservation);
            return;
        }

        if (error.status === 401) {
            auth.clearAuth();
            showAlert('Session expired. Please login again.', 'error');
            setTimeout(() => showAuthModal(), 1000);
            return;
        }

        showAlert(error.message || 'Failed to create reservation. Please try again.', 'error');
    }
}

function initializeProceedButton() {
    document.getElementById('proceed-btn').addEventListener('click', () => {
        if (selectedSeats.length === 0) return;

        if (!auth.isAuthenticated()) {
            showAlert('Please login to proceed with booking', 'info');
            showAuthModal();
            return;
        }

        submitReservation();
    });
}

function showPendingReservationModal(pendingRes) {
    const modal = document.createElement('div');
    modal.className = 'modal';
    modal.style.display = 'block';
    modal.innerHTML = `
        <div class="modal-content" style="max-width: 500px;">
            <h3 style="color: var(--primary-color); margin-bottom: 20px;">⚠️ Pending Reservation Found</h3>

            <div style="background: #f8f9fa; padding: 20px; border-radius: 8px; margin-bottom: 20px;">
                <p style="margin-bottom: 15px; color: var(--text-secondary);">
                    You have an incomplete booking that needs to be completed or cancelled first.
                </p>

                <div style="border-left: 4px solid var(--primary-color); padding-left: 15px; margin-bottom: 10px;">
                    <div style="font-weight: 600; font-size: 18px; margin-bottom: 8px;">${esc(pendingRes.movie_title)}</div>
                    <div style="color: var(--text-secondary); margin-bottom: 5px;">📍 ${esc(pendingRes.screen_name)}</div>
                    <div style="color: var(--text-secondary); margin-bottom: 5px;">🕐 ${esc(formatShowTimeIST(pendingRes.start_at))}</div>
                    <div style="color: var(--text-secondary); margin-bottom: 5px;">🪑 Seats: ${esc(pendingRes.seat_codes.join(', '))}</div>
                    <div style="font-weight: 600; color: var(--primary-color); margin-top: 10px;">
                        Total: ₹${(pendingRes.total_amount / 100).toFixed(2)}
                    </div>
                </div>

                <div style="background: #fff3cd; padding: 10px; border-radius: 6px; border: 1px solid #ffc107; margin-top: 15px;">
                    <small style="color: #856404;">
                        ⏱️ This reservation expires at ${esc(formatTimeIST(pendingRes.expires_at))}
                    </small>
                </div>
            </div>

            <div style="display: flex; gap: 12px; flex-direction: column;">
                <button id="resume-btn" class="btn btn-primary" style="width: 100%;">Resume Payment</button>
                <button id="cancel-booking-btn" class="btn btn-secondary" style="width: 100%;">Cancel &amp; Start New Booking</button>
                <button id="close-modal-btn" class="btn btn-link" style="width: 100%;">Go Back</button>
            </div>
        </div>
    `;

    document.body.appendChild(modal);

    document.getElementById('resume-btn').addEventListener('click', () => {
        window.location.href = `/payment.html?reservationId=${pendingRes.id}`;
    });

    document.getElementById('cancel-booking-btn').addEventListener('click', async () => {
        if (!confirm('Are you sure you want to cancel your pending reservation?')) return;

        try {
            await bookings.cancelReservation(pendingRes.id);
            modal.remove();
            showAlert('Previous reservation cancelled.', 'success');
            await resync(currentShow.id);
            if (selectedSeats.length > 0) await submitReservation();
        } catch (error) {
            console.error('Error cancelling reservation:', error);
            showAlert('Failed to cancel reservation. Please try again.', 'error');
        }
    });

    document.getElementById('close-modal-btn').addEventListener('click', () => modal.remove());

    modal.addEventListener('click', (event) => {
        if (event.target === modal) modal.remove();
    });
}
