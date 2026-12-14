/**
 * Main App Module
 * Handles common functionality: auth modals, header, navigation
 */

import { esc } from './utils/html.js';
import { auth } from './api.js';

// State
let otpEmail = null;
let otpCode = null; // Store the entered OTP
let otpAttempts = 0;
let resendTimer = null;

// Initialize app
document.addEventListener('DOMContentLoaded', () => {
    initHeader();

    // Pages for signed-in users, such as payment and profile, have no login dialogs.
    if (document.getElementById('auth-modal')) {
        initAuthModal();
        initOTPModal();
        initSignupDetailsModal();
    }
});

// Header management
function initHeader() {
    const profileBtn = document.getElementById('profile-btn');

    profileBtn.addEventListener('click', () => {
        if (auth.isAuthenticated()) {
            window.location.href = 'profile.html';
        } else {
            showAuthModal();
        }
    });

    updateHeaderUI();
}

function updateHeaderUI() {
    const profileBtn = document.getElementById('profile-btn');
    const user = auth.getCurrentUser();

    if (user) {
        profileBtn.innerHTML = `<span class="profile-icon">👤 ${esc(user.name.split(' ')[0])}</span>`;
    } else {
        profileBtn.innerHTML = `<span class="profile-icon">👤</span>`;
    }
}

// Auth Modal
function initAuthModal() {
    const modal = document.getElementById('auth-modal');
    const closeBtns = modal.querySelectorAll('.close-btn');
    const tabBtns = modal.querySelectorAll('.tab-btn');
    const loginForm = document.getElementById('login-form');
    const signupForm = document.getElementById('signup-form');

    // Close modal
    closeBtns.forEach(btn => {
        btn.addEventListener('click', () => {
            modal.classList.add('hidden');
        });
    });

    // Click outside to close
    modal.addEventListener('click', (e) => {
        if (e.target === modal) {
            modal.classList.add('hidden');
        }
    });

    // Tab switching
    tabBtns.forEach(btn => {
        btn.addEventListener('click', () => {
            const targetTab = btn.dataset.tab;

            // Update active tab button
            tabBtns.forEach(b => b.classList.remove('active'));
            btn.classList.add('active');

            // Show corresponding content
            document.querySelectorAll('.tab-content').forEach(content => {
                content.classList.remove('active');
            });
            document.getElementById(`${targetTab}-tab`).classList.add('active');
        });
    });

    // Login form
    loginForm.addEventListener('submit', async (e) => {
        e.preventDefault();
        const email = document.getElementById('login-email').value;
        const password = document.getElementById('login-password').value;

        try {
            showLoading(loginForm);
            const result = await auth.login(email, password);

            if (result.success) {
                modal.classList.add('hidden');
                updateHeaderUI();
                showAlert('Login successful!', 'success');

                // Reload if on profile page or redirect
                if (window.location.pathname.includes('profile')) {
                    window.location.reload();
                }
            }
        } catch (error) {
            showAlert(error.message || 'Login failed', 'error');
        } finally {
            hideLoading(loginForm);
        }
    });

    // Forgot Password link
    const forgotPasswordLink = document.getElementById('forgot-password-link');
    if (forgotPasswordLink) {
        forgotPasswordLink.addEventListener('click', (e) => {
            e.preventDefault();
            modal.classList.add('hidden');
            showForgotPasswordModal();
        });
    }

    // Signup form
    signupForm.addEventListener('submit', async (e) => {
        e.preventDefault();
        const email = document.getElementById('signup-email').value;

        try {
            showLoading(signupForm);
            const result = await auth.requestSignupOTP(email);

            if (result.success) {
                otpEmail = email;
                otpAttempts = 0;
                modal.classList.add('hidden');
                showOTPModal('signup');
            }
        } catch (error) {
            showAlert(error.message || 'Failed to send OTP', 'error');
        } finally {
            hideLoading(signupForm);
        }
    });
}

function showAuthModal() {
    const modal = document.getElementById('auth-modal');
    modal.classList.remove('hidden');
}

// OTP Modal
function initOTPModal() {
    const modal = document.getElementById('otp-modal');
    const closeBtns = modal.querySelectorAll('.close-btn');
    const form = document.getElementById('otp-form');
    const inputs = modal.querySelectorAll('.otp-digit');
    const resendBtn = document.getElementById('resend-otp');

    // Close modal
    closeBtns.forEach(btn => {
        btn.addEventListener('click', () => {
            modal.classList.add('hidden');
            clearOTPInputs();
        });
    });

    // OTP input handling
    inputs.forEach((input, index) => {
        input.addEventListener('input', (e) => {
            if (e.target.value.length === 1) {
                if (index < inputs.length - 1) {
                    inputs[index + 1].focus();
                }
            }
        });

        input.addEventListener('keydown', (e) => {
            if (e.key === 'Backspace' && !e.target.value && index > 0) {
                inputs[index - 1].focus();
            }
        });
    });

    // Form submission
    form.addEventListener('submit', async (e) => {
        e.preventDefault();
        const otp = Array.from(inputs).map(input => input.value).join('');

        if (otp.length !== 6) {
            showAlert('Please enter complete OTP', 'error');
            return;
        }

        try {
            showLoading(form);

            // Store the OTP code and close OTP modal
            otpCode = otp;
            modal.classList.add('hidden');

            // Handle different contexts
            const context = window.otpContext || 'signup';
            if (context === 'signup') {
                // Show signup details modal to complete registration
                showSignupDetailsModal();
            } else if (context === 'password-reset') {
                // Show reset password modal
                showResetPasswordModal();
            }
        } catch (error) {
            otpAttempts++;
            updateOTPAttempts();

            if (otpAttempts >= 3) {
                showAlert('Too many failed attempts. Please try again after 15 minutes.', 'error');
                modal.classList.add('hidden');
            } else {
                showAlert(`Invalid OTP. ${3 - otpAttempts} attempts remaining.`, 'error');
            }
        } finally {
            hideLoading(form);
        }
    });

    // Resend OTP
    resendBtn.addEventListener('click', async () => {
        try {
            await auth.requestSignupOTP(otpEmail);
            showAlert('OTP resent successfully', 'success');
            startResendTimer();
        } catch (error) {
            showAlert('Failed to resend OTP', 'error');
        }
    });
}

function showOTPModal(context) {
    const modal = document.getElementById('otp-modal');
    const message = document.getElementById('otp-message');

    if (context === 'signup') {
        message.textContent = `We've sent a 6-digit code to ${otpEmail}`;
    } else if (context === 'password-reset') {
        message.textContent = `We've sent a password reset code to ${otpEmail}`;
    }

    // Store context for later use
    window.otpContext = context;

    modal.classList.remove('hidden');
    document.querySelector('.otp-digit').focus();
    startResendTimer();
}

function clearOTPInputs() {
    document.querySelectorAll('.otp-digit').forEach(input => {
        input.value = '';
    });
}

function updateOTPAttempts() {
    const attemptsEl = document.getElementById('otp-attempts');
    if (otpAttempts > 0) {
        attemptsEl.textContent = `${3 - otpAttempts} attempts remaining`;
    }
}

function startResendTimer() {
    const resendBtn = document.getElementById('resend-otp');
    let seconds = 60;

    resendBtn.disabled = true;
    resendBtn.textContent = `Resend OTP (${seconds}s)`;

    if (resendTimer) clearInterval(resendTimer);

    resendTimer = setInterval(() => {
        seconds--;
        resendBtn.textContent = `Resend OTP (${seconds}s)`;

        if (seconds <= 0) {
            clearInterval(resendTimer);
            resendBtn.disabled = false;
            resendBtn.textContent = 'Resend OTP';
        }
    }, 1000);
}

// Signup Details Modal
function initSignupDetailsModal() {
    const modal = document.getElementById('signup-details-modal');
    const form = document.getElementById('signup-details-form');

    form.addEventListener('submit', async (e) => {
        e.preventDefault();

        const name = document.getElementById('signup-name').value;
        const mobile = document.getElementById('signup-mobile').value;
        const password = document.getElementById('signup-password').value;

        try {
            showLoading(form);

            // Use the OTP code entered by user
            if (!otpCode) {
                throw new Error('OTP verification required');
            }

            const result = await auth.verifySignupOTP(otpEmail, otpCode, name, mobile, password);

            if (result.success) {
                modal.classList.add('hidden');
                updateHeaderUI();
                showAlert('Account created successfully!', 'success');

                // Reset form
                form.reset();
            }
        } catch (error) {
            showAlert(error.message || 'Signup failed', 'error');
        } finally {
            hideLoading(form);
        }
    });
}

function showSignupDetailsModal() {
    const modal = document.getElementById('signup-details-modal');
    modal.classList.remove('hidden');
}

// Utility functions
function showLoading(form) {
    const submitBtn = form.querySelector('button[type="submit"]');
    submitBtn.disabled = true;
    submitBtn.dataset.originalText = submitBtn.textContent;
    submitBtn.textContent = 'Loading...';
}

function hideLoading(form) {
    const submitBtn = form.querySelector('button[type="submit"]');
    submitBtn.disabled = false;
    submitBtn.textContent = submitBtn.dataset.originalText;
}

export function showAlert(message, type = 'info', options = {}) {
    // Remove existing alerts
    const existingAlerts = document.querySelectorAll('.alert');
    existingAlerts.forEach(alert => alert.remove());

    const alert = document.createElement('div');
    alert.className = `alert alert-${type}`;

    // Add close button if manual close is enabled
    if (options.manualClose) {
        const closeBtn = document.createElement('span');
        closeBtn.innerHTML = '&times;';
        closeBtn.style.cssText = 'position: absolute; top: 10px; right: 15px; font-size: 28px; font-weight: bold; cursor: pointer; opacity: 0.7;';
        closeBtn.onmouseover = () => closeBtn.style.opacity = '1';
        closeBtn.onmouseout = () => closeBtn.style.opacity = '0.7';
        closeBtn.onclick = () => {
            alert.remove();
            if (options.onClose) options.onClose();
        };
        alert.appendChild(closeBtn);
        alert.style.position = 'relative';
    }

    // Create content wrapper
    const contentDiv = document.createElement('div');

    // Messages can contain server or user text, so they are plain text unless a
    // caller has built trusted HTML and says so.
    if (options.html) {
        contentDiv.innerHTML = message;
    } else {
        contentDiv.style.whiteSpace = 'pre-line';
        contentDiv.textContent = message;
    }

    alert.appendChild(contentDiv);

    // Check if a modal is open and insert alert inside it
    const openModal = document.querySelector('.modal:not(.hidden)');
    if (openModal) {
        const modalContent = openModal.querySelector('.modal-content');
        const firstChild = modalContent.firstElementChild;
        modalContent.insertBefore(alert, firstChild);
    } else {
        // Otherwise insert in main content
        const main = document.querySelector('main') ?? document.body;
        main.insertBefore(alert, main.firstChild);
    }

    // Auto-remove after timeout if not manual close
    if (!options.manualClose) {
        setTimeout(() => {
            alert.remove();
        }, options.timeout || 5000);
    }
}

// Forgot Password Modal
function showForgotPasswordModal() {
    const modal = document.getElementById('forgot-password-modal');
    modal.classList.remove('hidden');
    document.getElementById('forgot-password-email').value = '';
}

function showResetPasswordModal() {
    const modal = document.getElementById('reset-password-modal');
    modal.classList.remove('hidden');
    // Clear password fields
    document.getElementById('reset-new-password').value = '';
    document.getElementById('reset-confirm-password').value = '';
}

function initForgotPasswordModal() {
    const modal = document.getElementById('forgot-password-modal');
    if (!modal) return; // Modal not on this page

    const closeBtns = modal.querySelectorAll('.close-btn');
    const form = document.getElementById('forgot-password-form');

    // Close modal
    closeBtns.forEach(btn => {
        btn.addEventListener('click', () => {
            modal.classList.add('hidden');
        });
    });

    // Click outside to close
    modal.addEventListener('click', (e) => {
        if (e.target === modal) {
            modal.classList.add('hidden');
        }
    });

    // Submit form
    form.addEventListener('submit', async (e) => {
        e.preventDefault();
        const email = document.getElementById('forgot-password-email').value;

        try {
            showLoading(form);
            await auth.requestPasswordReset(email);
            otpEmail = email;
            otpAttempts = 0;
            modal.classList.add('hidden');
            showOTPModal('password-reset');
        } catch (error) {
            showAlert(error.message, 'error');
        } finally {
            hideLoading(form);
        }
    });
}

// Reset Password Modal
function initResetPasswordModal() {
    const modal = document.getElementById('reset-password-modal');
    if (!modal) return; // Modal not on this page

    const closeBtns = modal.querySelectorAll('.close-btn');
    const form = document.getElementById('reset-password-form');

    // Close modal
    closeBtns.forEach(btn => {
        btn.addEventListener('click', () => {
            modal.classList.add('hidden');
        });
    });

    // Click outside to close
    modal.addEventListener('click', (e) => {
        if (e.target === modal) {
            modal.classList.add('hidden');
        }
    });

    // Submit form
    form.addEventListener('submit', async (e) => {
        e.preventDefault();
        const newPassword = document.getElementById('reset-new-password').value;
        const confirmPassword = document.getElementById('reset-confirm-password').value;

        if (newPassword !== confirmPassword) {
            showAlert('Passwords do not match', 'error');
            return;
        }

        if (newPassword.length < 8) {
            showAlert('Password must be at least 8 characters', 'error');
            return;
        }

        try {
            showLoading(form);
            await auth.confirmPasswordReset(otpEmail, otpCode, newPassword);
            modal.classList.add('hidden');
            showAlert('Password reset successful! You can now login with your new password.', 'success');
            setTimeout(showAuthModal, 2000);
        } catch (error) {
            showAlert(error.message, 'error');
        } finally {
            hideLoading(form);
        }
    });
}

// Initialize forgot password modals
document.addEventListener('DOMContentLoaded', () => {
    initForgotPasswordModal();
    initResetPasswordModal();
});

// Export for use in other modules
export { updateHeaderUI, showAuthModal };

// Links and reload buttons are marked up with data attributes. Inline handlers
// would need a Content-Security-Policy that allows any inline script.
document.addEventListener('click', (event) => {
    const link = event.target.closest('[data-href]');
    if (link) window.location.href = link.dataset.href;
    if (event.target.closest('[data-reload]')) window.location.reload();
});
