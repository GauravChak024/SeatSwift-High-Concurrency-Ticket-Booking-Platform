/**
 * Payment Page Module
 *
 * The publishable key comes from the API, so no Stripe key lives in the frontend.
 * Payment success in the browser is only a hint: the booking is confirmed once
 * the server has checked with Stripe.
 */

import { auth, payments, bookings } from '../api.js';
import { showAlert } from '../app.js';
import { formatDateLongIST, formatTimeIST, formatTimeRemaining } from '../utils/timezone.js';
import { esc } from '../utils/html.js';

let stripe;
let elements;
let reservationData;
let timerInterval;

document.addEventListener('DOMContentLoaded', async () => {
    if (!auth.isAuthenticated()) {
        showAlert('Please login to continue', 'error');
        setTimeout(() => { window.location.href = 'index.html'; }, 1500);
        return;
    }

    const params = new URLSearchParams(window.location.search);
    const reservationId = params.get('reservationId');

    if (!reservationId) {
        showAlert('No reservation found', 'error');
        setTimeout(() => { window.location.href = 'index.html'; }, 2000);
        return;
    }

    document.getElementById('profile-btn')?.addEventListener('click', () => {
        window.location.href = 'profile.html';
    });

    try {
        if (!await loadReservation(reservationId)) return;

        // Back from a bank's 3-D Secure page: Stripe adds the intent to the URL.
        const returnedIntent = params.get('payment_intent');
        if (returnedIntent) {
            await verifyPayment(returnedIntent);
            return;
        }

        await initializeStripe(reservationId);
        startTimer();
        setupPaymentFormHandler();
    } catch (error) {
        console.error('Page initialization error:', error);

        if (error.status === 401) {
            auth.clearAuth();
            showAlert('Session expired. Redirecting to login...', 'error');
            setTimeout(() => { window.location.href = 'index.html'; }, 3000);
            return;
        }

        showAlert(`Failed to initialize payment: ${error.message}`, 'error');
    }
});

async function loadReservation(reservationId) {
    reservationData = await bookings.getReservation(reservationId);

    if (reservationData.status === 'confirmed' || reservationData.status === 'checked_in') {
        window.location.replace('profile.html');
        return false;
    }

    if (reservationData.status === 'expired' || reservationData.status === 'cancelled') {
        showAlert('This reservation is no longer valid. Please make a new booking.', 'error');
        setTimeout(() => window.location.replace('index.html'), 2000);
        return false;
    }

    displayBookingSummary();
    return true;
}

function displayBookingSummary() {
    const { movie_title, start_at, seat_labels, ticket_subtotal, total_amount } = reservationData;

    document.getElementById('movie-details').innerHTML = `
        <div class="movie-info">
            <h3>${esc(movie_title)}</h3>
            <div class="movie-meta">
                <div>📅 ${esc(formatDateLongIST(start_at))}</div>
                <div>🕐 ${esc(formatTimeIST(start_at))}</div>
                <div class="seat-list">
                    ${seat_labels.map((label) => `<span class="seat-tag">${esc(label)}</span>`).join('')}
                </div>
            </div>
        </div>
    `;

    document.getElementById('seat-count').textContent = seat_labels.length;
    document.getElementById('tickets-amount').textContent = ticket_subtotal / 100;
    document.getElementById('convenience-fee').textContent = (total_amount - ticket_subtotal) / 100;
    document.getElementById('total-amount').textContent = total_amount / 100;
}

async function initializeStripe(reservationId) {
    const publishableKey = await payments.getPublishableKey();
    if (!publishableKey) throw new Error('Payments are not configured on the server');

    stripe = Stripe(publishableKey);

    const intent = await payments.createIntent(reservationId);
    document.getElementById('payment-form').dataset.paymentIntentId = intent.paymentIntentId;

    elements = stripe.elements({ clientSecret: intent.clientSecret, appearance: { theme: 'night' } });
    elements.create('payment', { layout: { type: 'tabs', defaultCollapsed: false } }).mount('#payment-element');
}

function setSubmitting(submitting) {
    document.getElementById('submit-button').disabled = submitting;
    document.getElementById('spinner').style.display = submitting ? 'inline-block' : 'none';
    document.getElementById('button-text').textContent = submitting ? 'Processing...' : 'Pay Now';
}

function setupPaymentFormHandler() {
    const paymentForm = document.getElementById('payment-form');

    paymentForm.addEventListener('submit', async (event) => {
        event.preventDefault();
        setSubmitting(true);

        try {
            const result = await stripe.confirmPayment({
                elements,
                confirmParams: {
                    return_url: `${window.location.origin}/payment.html?reservationId=${reservationData.id}`,
                },
                redirect: 'if_required',
            });

            if (result.error) {
                showAlert(result.error.message || 'Payment failed', 'error');
                setSubmitting(false);
                return;
            }

            await verifyPayment(paymentForm.dataset.paymentIntentId);
        } catch (error) {
            console.error('Payment error:', error);
            showAlert(error.message || 'Payment failed', 'error');
            setSubmitting(false);
        }
    });
}

async function verifyPayment(paymentIntentId) {
    await payments.verify(paymentIntentId, reservationData.id);

    clearInterval(timerInterval);
    document.querySelector('.payment-container')?.style.setProperty('display', 'none');
    document.getElementById('reservation-timer')?.style.setProperty('display', 'none');

    const code = reservationData.booking_code.toUpperCase();

    showAlert(`
        <div style="text-align: center; font-size: 16px; padding-right: 30px;">
            <div style="font-size: 32px; margin-bottom: 10px;">🎉</div>
            <div style="font-size: 20px; font-weight: bold; margin-bottom: 15px;">Booking Confirmed!</div>
            <div style="background: rgba(255,255,255,0.1); padding: 15px; border-radius: 8px; margin: 15px 0;">
                <div style="margin: 8px 0; font-size: 24px; font-family: monospace; font-weight: bold; color: #ffd700; letter-spacing: 2px;">${esc(code)}</div>
                <div style="margin: 8px 0; font-size: 12px; opacity: 0.8;">↑ Your Booking Code ↑</div>
                <div style="margin: 8px 0;"><strong>Movie:</strong> ${esc(reservationData.movie_title)}</div>
                <div style="margin: 8px 0;"><strong>Seats:</strong> ${esc(reservationData.seat_labels.join(', '))}</div>
                <div style="margin: 8px 0;"><strong>Amount:</strong> ₹${(reservationData.total_amount / 100).toFixed(2)}</div>
            </div>
            <div style="margin-top: 15px; font-size: 14px; font-weight: bold;">Show this code at the gate for check-in</div>
            <div style="margin-top: 10px; font-size: 13px; opacity: 0.8;">Click the × button to view your bookings</div>
        </div>
    `, 'success', {
        html: true,
        manualClose: true,
        onClose: () => { window.location.href = 'profile.html'; },
    });
}

function startTimer() {
    const timerText = document.getElementById('timer-text');
    const timerBanner = document.getElementById('reservation-timer');
    const submitButton = document.getElementById('submit-button');

    timerInterval = setInterval(() => {
        const timeRemaining = formatTimeRemaining(reservationData.expires_at);

        if (timeRemaining === '0:00') {
            clearInterval(timerInterval);
            timerText.textContent = 'Time expired!';
            timerBanner.classList.add('expired');
            submitButton.disabled = true;
            showAlert('Reservation expired. Redirecting...', 'error');
            setTimeout(() => { window.location.href = 'index.html'; }, 3000);
            return;
        }

        timerText.textContent = `Time remaining: ${timeRemaining}`;
    }, 1000);
}
