/**
 * Profile page: account details and booking history.
 */

import { auth, bookings as bookingsApi } from '../api.js';
import { showAlert } from '../app.js';
import { esc } from '../utils/html.js';

let newEmail = '';
let emailOtp = '';
let passwordOtp = '';

document.addEventListener('DOMContentLoaded', async () => {
    // Check authentication
    if (!auth.isAuthenticated()) {
        window.location.href = 'index.html';
        return;
    }

    try {
        const user = auth.getCurrentUser();

        document.getElementById('user-name').textContent = user.name;
        document.getElementById('user-email').textContent = user.email;
        document.getElementById('user-mobile').textContent = user.mobile || 'Not provided';
        document.getElementById('user-role').textContent = user.role;

        // Update header
        document.getElementById('profile-btn').innerHTML =
            `<span class="profile-icon">👤 ${esc(user.name.split(' ')[0])}</span>`;

    } catch (error) {
        console.error('Error loading profile:', error);
        showAlert('Failed to load profile', 'error');
    }

    // Logout handler
    document.getElementById('logout-btn').addEventListener('click', async () => {
        await auth.logout().catch(() => auth.clearAuth());
        window.location.href = 'index.html';
    });

    // Change Email button
    document.getElementById('change-email-btn').addEventListener('click', () => {
        document.getElementById('change-email-modal').classList.remove('hidden');
    });

    // Reset Password button
    document.getElementById('reset-password-btn').addEventListener('click', () => {
        document.getElementById('reset-password-profile-modal').classList.remove('hidden');
    });

    // Load bookings
    loadUserBookings();

    // Initialize modals
    initChangeEmailModal();
    initResetPasswordModal();
});

// Load user bookings
async function loadUserBookings() {
    try {
        const pending = await bookingsApi.getPendingReservation();
        if (pending) {
            displayPendingReservation({
                reservationId: pending.id,
                movieTitle: pending.movie_title,
                showTime: pending.start_at,
                screenName: pending.screen_name,
                seats: pending.seat_codes,
                totalAmount: pending.total_amount,
                expiresAt: pending.expires_at,
            });
        }

        const data = { success: true, bookings: await bookingsApi.getMyBookings() };

        if (data.success && data.bookings && data.bookings.length > 0) {
            displayBookings(data.bookings);
        } else {
            document.getElementById('bookings-list').innerHTML =
                '<p style="color: var(--text-secondary);">No bookings yet. Start booking your favorite movies!</p>';
        }
    } catch (error) {
        console.error('Error loading bookings:', error);
        document.getElementById('bookings-list').innerHTML =
            '<p style="color: var(--error-color);">Failed to load bookings. Please try again.</p>';
    }
}

// Display pending reservation banner
function displayPendingReservation(pending) {
    const formatDate = (dateStr) => {
        const date = new Date(dateStr);
        return date.toLocaleString('en-IN', {
            timeZone: 'Asia/Kolkata',
            day: '2-digit',
            month: 'short',
            year: 'numeric',
            hour: '2-digit',
            minute: '2-digit'
        });
    };

    const formatAmount = (paise) => {
        return '₹' + (paise / 100).toFixed(2);
    };

    const expiresAt = new Date(pending.expiresAt);
    const now = new Date();
    const minutesLeft = Math.max(0, Math.floor((expiresAt - now) / 60000));

    const banner = document.createElement('div');
    banner.id = 'pending-reservation-banner';
    banner.style.cssText = `
        background: linear-gradient(135deg, #f59e0b 0%, #d97706 100%);
        color: white;
        padding: 20px;
        border-radius: 8px;
        margin-bottom: 20px;
        box-shadow: 0 4px 6px rgba(0,0,0,0.1);
    `;

    banner.innerHTML = `
        <div style="display: flex; justify-content: space-between; align-items: center; flex-wrap: wrap; gap: 15px;">
            <div style="flex: 1; min-width: 300px;">
                <div style="display: flex; align-items: center; gap: 10px; margin-bottom: 10px;">
                    <span style="font-size: 24px;">⏰</span>
                    <h3 style="margin: 0; font-size: 18px;">Pending Payment - ${minutesLeft} minutes left</h3>
                </div>
                <div style="font-size: 14px; opacity: 0.95; line-height: 1.6;">
                    <p style="margin: 5px 0;"><strong>${esc(pending.movieTitle)}</strong></p>
                    <p style="margin: 5px 0;">Show: ${esc(formatDate(pending.showTime))} | Screen: ${esc(pending.screenName)}</p>
                    <p style="margin: 5px 0;">Seats: ${esc(pending.seats.join(', '))}</p>
                    <p style="margin: 5px 0; font-size: 16px; font-weight: 600;">Amount: ${formatAmount(pending.totalAmount)}</p>
                </div>
            </div>
            <div style="display: flex; gap: 10px; flex-wrap: wrap;">
                <button id="resume-payment-btn" style="
                    background: white;
                    color: #d97706;
                    border: none;
                    padding: 12px 24px;
                    border-radius: 6px;
                    cursor: pointer;
                    font-weight: 600;
                    font-size: 14px;
                    transition: all 0.3s;
                ">
                    Resume Payment
                </button>
                <button id="cancel-pending-btn" style="
                    background: rgba(255,255,255,0.2);
                    color: white;
                    border: 2px solid white;
                    padding: 12px 24px;
                    border-radius: 6px;
                    cursor: pointer;
                    font-weight: 600;
                    font-size: 14px;
                    transition: all 0.3s;
                ">
                    Cancel Booking
                </button>
            </div>
        </div>
    `;

    // Insert at the top of bookings section
    const bookingsList = document.getElementById('bookings-list');
    bookingsList.parentNode.insertBefore(banner, bookingsList);

    // Add event listeners
    document.getElementById('resume-payment-btn').addEventListener('click', () => {
        window.location.href = `payment.html?reservationId=${pending.reservationId}`;
    });

    document.getElementById('cancel-pending-btn').addEventListener('click', async () => {
        if (confirm('Are you sure you want to cancel this booking? Your seats will be released.')) {
            try {
                await bookingsApi.cancelReservation(pending.reservationId);
                banner.remove();
                showAlert('Booking cancelled', 'success');
                loadUserBookings();
            } catch (error) {
                showAlert(error.message, 'error');
            }
        }
    });
}

// Display bookings in a table
function displayBookings(bookings) {
    const formatDate = (dateStr) => {
        const date = new Date(dateStr);
        return date.toLocaleString('en-IN', {
            timeZone: 'Asia/Kolkata',
            day: '2-digit',
            month: 'short',
            year: 'numeric',
            hour: '2-digit',
            minute: '2-digit'
        });
    };

    const formatAmount = (paise) => {
        return '₹' + (paise / 100).toFixed(2);
    };

    const getStatusBadge = (status) => {
        const colors = {
            confirmed: '#10b981',
            pending: '#f59e0b',
            cancelled: '#ef4444',
            expired: '#6b7280',
            checked_in: '#3b82f6'
        };
        return `<span style="background: ${colors[status] || '#6b7280'}; color: white; padding: 4px 12px; border-radius: 12px; font-size: 12px; text-transform: uppercase;">${status}</span>`;
    };

    const html = `
        <div style="overflow-x: auto;">
            <table style="width: 100%; border-collapse: collapse;">
                <thead>
                    <tr style="border-bottom: 2px solid var(--border-color);">
                        <th style="padding: 12px; text-align: left;">Booking Code</th>
                        <th style="padding: 12px; text-align: left;">Movie</th>
                        <th style="padding: 12px; text-align: left;">Show Time</th>
                        <th style="padding: 12px; text-align: left;">Screen</th>
                        <th style="padding: 12px; text-align: left;">Seats</th>
                        <th style="padding: 12px; text-align: right;">Amount</th>
                        <th style="padding: 12px; text-align: center;">Status</th>
                    </tr>
                </thead>
                <tbody>
                    ${bookings.map(booking => `
                        <tr style="border-bottom: 1px solid var(--border-color);">
                            <td style="padding: 12px; font-family: monospace; font-weight: bold; font-size: 16px; color: var(--primary-color);">${booking.bookingCode ? esc(booking.bookingCode.toUpperCase()) : 'N/A'}</td>
                            <td style="padding: 12px;">
                                <div style="font-weight: 500;">${esc(booking.movieTitle)}</div>
                                <div style="font-size: 12px; color: var(--text-secondary);">${formatDate(booking.bookingDate)}</div>
                            </td>
                            <td style="padding: 12px;">${formatDate(booking.showTime)}</td>
                            <td style="padding: 12px;">${esc(booking.screenName)}</td>
                            <td style="padding: 12px;">${esc(booking.seats.join(', '))}</td>
                            <td style="padding: 12px; text-align: right; font-weight: 500;">${formatAmount(booking.totalAmount)}</td>
                            <td style="padding: 12px; text-align: center;">${getStatusBadge(booking.status)}</td>
                        </tr>
                    `).join('')}
                </tbody>
            </table>
        </div>
    `;

    document.getElementById('bookings-list').innerHTML = html;
}

// Change Email Modal
function initChangeEmailModal() {
    const modal = document.getElementById('change-email-modal');
    const form = document.getElementById('change-email-form');

    modal.querySelector('.close-btn').addEventListener('click', () => {
        modal.classList.add('hidden');
    });

    form.addEventListener('submit', async (e) => {
        e.preventDefault();
        newEmail = document.getElementById('new-email').value;

        try {
            await auth.requestEmailChange(newEmail);
            modal.classList.add('hidden');
            document.getElementById('confirm-email-modal').classList.remove('hidden');
            showAlert('Verification code sent to your new email', 'success');
        } catch (error) {
            showAlert(error.message, 'error');
        }
    });
}

// Confirm Email Modal
const confirmEmailModal = document.getElementById('confirm-email-modal');
confirmEmailModal.querySelector('.close-btn').addEventListener('click', () => {
    confirmEmailModal.classList.add('hidden');
});

document.getElementById('confirm-email-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const inputs = document.querySelectorAll('#confirm-email-modal .otp-digit');
    emailOtp = Array.from(inputs).map(input => input.value).join('');

    if (emailOtp.length !== 6) {
        showAlert('Please enter complete code', 'error');
        return;
    }

    try {
        await auth.confirmEmailChange(newEmail, emailOtp);
        confirmEmailModal.classList.add('hidden');
        showAlert('Email changed successfully!', 'success');
        // Changing the email ends every session, this one included.
        setTimeout(() => {
            auth.clearAuth();
            window.location.href = 'index.html';
        }, 2000);
    } catch (error) {
        showAlert(error.message, 'error');
    }
});

// OTP input auto-focus
document.querySelectorAll('.otp-digit, .otp-digit-pwd').forEach((input, index, inputs) => {
    input.addEventListener('input', (e) => {
        if (e.target.value && index < inputs.length - 1) {
            inputs[index + 1].focus();
        }
    });
    input.addEventListener('keydown', (e) => {
        if (e.key === 'Backspace' && !e.target.value && index > 0) {
            inputs[index - 1].focus();
        }
    });
});

// Reset Password Modal
function initResetPasswordModal() {
    const modal = document.getElementById('reset-password-profile-modal');
    const sendBtn = document.getElementById('send-reset-otp-btn');

    modal.querySelector('.close-btn').addEventListener('click', () => {
        modal.classList.add('hidden');
    });

    sendBtn.addEventListener('click', async () => {
        const user = auth.getCurrentUser();

        try {
            await auth.requestPasswordReset(user.email);
            modal.classList.add('hidden');
            document.getElementById('password-otp-modal').classList.remove('hidden');
            showAlert('Verification code sent to your email', 'success');
        } catch (error) {
            showAlert(error.message, 'error');
        }
    });
}

// Password OTP Modal
const pwdOtpModal = document.getElementById('password-otp-modal');
pwdOtpModal.querySelector('.close-btn').addEventListener('click', () => {
    pwdOtpModal.classList.add('hidden');
});

document.getElementById('password-otp-form').addEventListener('submit', (e) => {
    e.preventDefault();
    const inputs = document.querySelectorAll('.otp-digit-pwd');
    passwordOtp = Array.from(inputs).map(input => input.value).join('');

    if (passwordOtp.length !== 6) {
        showAlert('Please enter complete code', 'error');
        return;
    }

    pwdOtpModal.classList.add('hidden');
    document.getElementById('new-password-modal').classList.remove('hidden');
});

// New Password Modal
const newPwdModal = document.getElementById('new-password-modal');
newPwdModal.querySelector('.close-btn').addEventListener('click', () => {
    newPwdModal.classList.add('hidden');
});

document.getElementById('new-password-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const newPassword = document.getElementById('new-password').value;
    const confirmPassword = document.getElementById('confirm-new-password').value;

    if (newPassword !== confirmPassword) {
        showAlert('Passwords do not match', 'error');
        return;
    }

    const user = auth.getCurrentUser();

    try {
        await auth.confirmPasswordReset(user.email, passwordOtp, newPassword);
        newPwdModal.classList.add('hidden');
        showAlert('Password updated successfully!', 'success');
        // A new password ends every session, this one included.
        setTimeout(() => {
            auth.clearAuth();
            window.location.href = 'index.html';
        }, 2000);
    } catch (error) {
        showAlert(error.message, 'error');
    }
});
