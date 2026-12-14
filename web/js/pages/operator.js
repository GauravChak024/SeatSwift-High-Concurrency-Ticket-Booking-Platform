/**
 * Operator Page Logic
 *
 * Handles gate operator check-in interface.
 */

import { auth, operatorApi } from '../api.js';
import { showAlert } from '../app.js';
import { formatShowTimeIST } from '../utils/timezone.js';
import { esc } from '../utils/html.js';

let currentBooking = null;
let selectedSeatIds = new Set();

// Initialize page
document.addEventListener('DOMContentLoaded', () => {
    checkAuth();
    setupEventListeners();
});

function checkAuth() {
    const user = auth.getCurrentUser();

    if (!auth.isAuthenticated() || !user) {
        showAlert('Please login to access operator interface', 'error');
        setTimeout(() => window.location.href = 'index.html', 1500);
        return;
    }

    // Check if user has operator or admin role
    if (user.role !== 'operator' && user.role !== 'admin') {
        showAlert('Access denied. Operator or admin role required.', 'error');
        setTimeout(() => window.location.href = 'index.html', 1500);
        return;
    }

    // Update profile button
    const profileBtn = document.getElementById('profile-name');
    if (profileBtn) {
        profileBtn.textContent = user.name;
    }
}

function setupEventListeners() {
    const bookingCodeInput = document.getElementById('booking-id');
    const fetchBtn = document.getElementById('fetch-btn');
    const checkinBtn = document.getElementById('checkin-btn');
    const profileBtn = document.getElementById('profile-btn');

    // Enter key on booking code input
    bookingCodeInput.addEventListener('keypress', (e) => {
        if (e.key === 'Enter') {
            fetchBookingDetails();
        }
    });

    // Fetch button
    fetchBtn.addEventListener('click', fetchBookingDetails);

    // Check-in button
    checkinBtn.addEventListener('click', performCheckin);

    // Profile button
    if (profileBtn) {
        profileBtn.addEventListener('click', () => {
            window.location.href = 'profile.html';
        });
    }
}

async function fetchBookingDetails() {
    const bookingCodeInput = document.getElementById('booking-id');
    const bookingCode = bookingCodeInput.value.trim().toLowerCase();

    if (!bookingCode) {
        showAlert('Please enter a booking code', 'error');
        return;
    }

    if (bookingCode.length !== 6 || !/^[a-z0-9]{6}$/.test(bookingCode)) {
        showAlert('Booking code must be 6 alphanumeric characters', 'error');
        return;
    }

    showLoading(true);
    hideResult();

    try {
        currentBooking = await operatorApi.getBooking(bookingCode);
        displayBookingSeats(currentBooking);
        document.getElementById('checkin-btn').style.display = 'block';
        document.getElementById('fetch-btn').textContent = 'Refresh Details';
    } catch (error) {
        console.error('Error fetching booking:', error);
        showAlert(error.message || 'Failed to fetch booking details', 'error');
    } finally {
        showLoading(false);
    }
}

function displayBookingSeats(booking) {
    const seatSelection = document.getElementById('seat-selection');
    const seatList = document.getElementById('seat-list');

    seatList.innerHTML = '';
    selectedSeatIds.clear();

    if (!booking.seats || booking.seats.length === 0) {
        seatSelection.style.display = 'none';
        return;
    }

    // Show seat selection
    seatSelection.style.display = 'block';

    // Create checkboxes for each seat
    booking.seats.forEach(seat => {
        const seatDiv = document.createElement('label');
        seatDiv.className = 'seat-checkbox';

        if (seat.status === 'checked_in') {
            seatDiv.classList.add('already-checked-in');
            seatDiv.innerHTML = `
                <input type="checkbox" disabled>
                <span>${esc(seat.seat_code)} ✓</span>
            `;
        } else if (seat.status === 'booked') {
            const checkbox = document.createElement('input');
            checkbox.type = 'checkbox';
            checkbox.value = seat.id;
            checkbox.addEventListener('change', (e) => {
                if (e.target.checked) {
                    selectedSeatIds.add(parseInt(seat.id));
                    seatDiv.classList.add('checked');
                } else {
                    selectedSeatIds.delete(parseInt(seat.id));
                    seatDiv.classList.remove('checked');
                }
            });

            const label = document.createElement('span');
            label.textContent = seat.seat_code;

            seatDiv.appendChild(checkbox);
            seatDiv.appendChild(label);
        }

        seatList.appendChild(seatDiv);
    });
}

async function performCheckin() {
    if (!currentBooking) {
        showAlert('Please fetch booking details first', 'error');
        return;
    }

    showLoading(true);
    hideResult();

    try {
        const data = await operatorApi.checkIn(currentBooking.booking_code, Array.from(selectedSeatIds));

        if (data.success && data.allowEntry) {
            displaySuccessResult(data.details);
            // Clear selection and hide check-in button
            document.getElementById('checkin-btn').style.display = 'none';
            document.getElementById('seat-selection').style.display = 'none';
        } else {
            displayErrorResult(data.reason || 'Check-in denied');
        }

    } catch (error) {
        console.error('Error during check-in:', error);
        displayErrorResult(error.message || 'Check-in failed');
    } finally {
        showLoading(false);
    }
}

function displaySuccessResult(details) {
    const resultSection = document.getElementById('result');

    const checkedInBadges = details.checkedInSeats.map(seat =>
        `<span class="seat-badge checked-in">${esc(seat)}</span>`
    ).join('');

    const alreadyCheckedInBadges = details.alreadyCheckedIn && details.alreadyCheckedIn.length > 0
        ? details.alreadyCheckedIn.map(seat =>
            `<span class="seat-badge checked-in">${esc(seat)} (already)</span>`
          ).join('')
        : '';

    const remainingBadges = details.remainingSeats && details.remainingSeats.length > 0
        ? details.remainingSeats.map(seat =>
            `<span class="seat-badge remaining">${esc(seat)}</span>`
          ).join('')
        : '';

    resultSection.className = 'result-section success';
    resultSection.innerHTML = `
        <div class="result-icon">✅</div>
        <div class="result-title">Check-in Successful!</div>

        <div class="result-details">
            <div class="detail-row">
                <span class="detail-label">Booking Code:</span>
                <span class="detail-value" style="font-family: monospace; font-size: 20px; font-weight: bold; color: var(--primary-color);">${esc(currentBooking.booking_code.toUpperCase())}</span>
            </div>
            <div class="detail-row">
                <span class="detail-label">Guest Name:</span>
                <span class="detail-value">${esc(details.userName)}</span>
            </div>
            <div class="detail-row">
                <span class="detail-label">Movie:</span>
                <span class="detail-value">${esc(details.movieTitle)}</span>
            </div>
            <div class="detail-row">
                <span class="detail-label">Screen:</span>
                <span class="detail-value">${esc(details.screenName)}</span>
            </div>
            <div class="detail-row">
                <span class="detail-label">Show Time:</span>
                <span class="detail-value">${esc(formatShowTimeIST(details.showTime))}</span>
            </div>
            ${details.checkedInSeats.length > 0 ? `
                <div class="detail-row">
                    <span class="detail-label">Checked-in Seats:</span>
                    <div class="seats-display">${checkedInBadges}</div>
                </div>
            ` : ''}
            ${alreadyCheckedInBadges ? `
                <div class="detail-row">
                    <span class="detail-label">Already Checked-in:</span>
                    <div class="seats-display">${alreadyCheckedInBadges}</div>
                </div>
            ` : ''}
            ${remainingBadges ? `
                <div class="detail-row">
                    <span class="detail-label">Remaining Seats:</span>
                    <div class="seats-display">${remainingBadges}</div>
                </div>
            ` : ''}
            <div class="detail-row">
                <span class="detail-label">Status:</span>
                <span class="detail-value" style="color: #28a745; font-weight: 600;">
                    ${details.fullyCheckedIn ? 'Fully Checked-in ✓' : 'Partially Checked-in'}
                </span>
            </div>
        </div>

        <button class="btn btn-primary" data-reload style="width: 100%; margin-top: 20px;">
            Check-in Another Booking
        </button>
    `;

    resultSection.style.display = 'block';
}

function displayErrorResult(reason) {
    const resultSection = document.getElementById('result');

    resultSection.className = 'result-section error';
    resultSection.innerHTML = `
        <div class="result-icon">❌</div>
        <div class="result-title">Check-in Denied</div>
        <p style="text-align: center; margin-top: 16px; font-size: 16px; color: #721c24;">
            ${esc(reason)}
        </p>
        <button class="btn btn-secondary" data-reload style="width: 100%; margin-top: 20px;">
            Try Again
        </button>
    `;

    resultSection.style.display = 'block';
}

function showLoading(show) {
    const loading = document.getElementById('loading');
    const fetchBtn = document.getElementById('fetch-btn');
    const checkinBtn = document.getElementById('checkin-btn');

    loading.style.display = show ? 'block' : 'none';
    fetchBtn.disabled = show;
    checkinBtn.disabled = show;
}

function hideResult() {
    const resultSection = document.getElementById('result');
    resultSection.style.display = 'none';
}
