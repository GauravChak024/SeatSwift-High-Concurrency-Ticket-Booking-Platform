package httpapi

import (
	"context"
	"net/http"
	"strings"

	"seatswift/internal/apperr"
	"seatswift/internal/auth"
	"seatswift/internal/mail"
)

// The same words whether or not the account exists.
const resetMessage = "If an account exists with this email, you will receive a password reset code."

func (s *Server) authRoutes(route router) {
	route("POST /api/auth/signup/request-otp", s.signupRequest, s.limitAttempts)
	route("POST /api/auth/signup/verify", s.signupVerify, s.limitFailures)
	route("POST /api/auth/login", s.login, s.limitFailures)
	route("POST /api/auth/password/reset/request", s.resetRequest, s.limitAttempts)
	route("POST /api/auth/password/reset/confirm", s.resetConfirm, s.limitFailures)
	route("POST /api/auth/email/change/request", s.emailChangeRequest, s.authenticate, s.limitAttempts)
	route("POST /api/auth/email/change/confirm", s.emailChangeConfirm, s.authenticate)
	route("POST /api/auth/logout", s.logout, s.authenticate)
	route("GET /api/auth/me", s.me, s.authenticate)
}

func (s *Server) sendCode(ctx context.Context, p auth.Purpose, email string) error {
	code, err := s.otps.Create(ctx, p, email)
	if err != nil {
		return err
	}
	// Sent directly rather than through the outbox: the user is waiting, and a
	// plaintext code must never be written to a job row.
	message, err := mail.OTP(email, code, string(p), s.cfg.Auth.OTP.TTL)
	if err != nil {
		return err
	}
	if err := s.mailer.Send(ctx, message); err != nil {
		s.log.ErrorContext(ctx, "code not sent", "purpose", p, "err", err)
		return apperr.New(http.StatusBadGateway, "EMAIL_FAILED", "Failed to send email. Please try again.")
	}
	return nil
}

func (s *Server) signupRequest(w http.ResponseWriter, r *http.Request) error {
	in, err := decode[struct{ Email emailAddress }](w, r)
	if err != nil {
		return err
	}
	if err := in.Email.validate("email"); err != nil {
		return err
	}
	email := string(in.Email)

	if taken, err := s.auth.EmailExists(r.Context(), email); err != nil {
		return err
	} else if taken {
		return apperr.Conflict("EMAIL_TAKEN", "An account with this email already exists. Please login instead.")
	}
	if err := s.sendCode(r.Context(), auth.PurposeSignup, email); err != nil {
		return err
	}
	return ok(w, body{"success": true, "message": "OTP sent to your email. Please check your inbox."})
}

func (s *Server) signupVerify(w http.ResponseWriter, r *http.Request) error {
	in, err := decode[struct {
		Email    emailAddress
		OTP      otpCode
		Name     string
		Mobile   *string
		Password newPassword
	}](w, r)
	if err != nil {
		return err
	}
	in.Name = strings.TrimSpace(in.Name)
	if err := firstError(
		in.Email.validate("email"),
		in.OTP.validate("otp"),
		check(in.Name != "" && len(in.Name) <= 255, "name: must be 1 to 255 characters"),
		check(in.Mobile == nil || len(*in.Mobile) <= 20, "mobile: must be at most 20 characters"),
		in.Password.validate("password"),
	); err != nil {
		return err
	}

	if err := s.otps.Verify(r.Context(), auth.PurposeSignup, string(in.Email), string(in.OTP)); err != nil {
		return err
	}
	user, token, err := s.auth.CreateUser(r.Context(), auth.NewUser{
		Email: string(in.Email), Name: in.Name, Mobile: in.Mobile, Password: string(in.Password), Role: auth.RoleUser,
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, body{"success": true, "user": user, "token": token})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) error {
	in, err := decode[struct {
		Email    emailAddress
		Password string
	}](w, r)
	if err != nil {
		return err
	}
	if err := firstError(
		in.Email.validate("email"),
		check(in.Password != "" && len(in.Password) <= 72, "password: must be 1 to 72 characters"),
	); err != nil {
		return err
	}

	user, token, err := s.auth.Login(r.Context(), string(in.Email), in.Password)
	if err != nil {
		return err
	}
	return ok(w, body{"success": true, "user": user, "token": token})
}

// resetRequest answers before looking the account up. The response, and how long
// it takes, are the same either way, so it can't be used to probe for accounts.
func (s *Server) resetRequest(w http.ResponseWriter, r *http.Request) error {
	in, err := decode[struct{ Email emailAddress }](w, r)
	if err != nil {
		return err
	}
	if err := in.Email.validate("email"); err != nil {
		return err
	}

	email := string(in.Email)
	s.inBackground(r.Context(), "password reset code", func(ctx context.Context) error {
		exists, err := s.auth.EmailExists(ctx, email)
		if err != nil || !exists {
			return err
		}
		return s.sendCode(ctx, auth.PurposePasswordReset, email)
	})
	return ok(w, body{"success": true, "message": resetMessage})
}

func (s *Server) resetConfirm(w http.ResponseWriter, r *http.Request) error {
	in, err := decode[struct {
		Email       emailAddress
		OTP         otpCode
		NewPassword newPassword
	}](w, r)
	if err != nil {
		return err
	}
	if err := firstError(in.Email.validate("email"), in.OTP.validate("otp"), in.NewPassword.validate("newPassword")); err != nil {
		return err
	}

	if err := s.otps.Verify(r.Context(), auth.PurposePasswordReset, string(in.Email), string(in.OTP)); err != nil {
		return err
	}
	if err := s.auth.ChangePassword(r.Context(), string(in.Email), string(in.NewPassword)); err != nil {
		return err
	}
	return ok(w, body{"success": true, "message": "Password updated successfully. You can now login with your new password."})
}

func (s *Server) emailChangeRequest(w http.ResponseWriter, r *http.Request) error {
	in, err := decode[struct{ NewEmail emailAddress }](w, r)
	if err != nil {
		return err
	}
	if err := in.NewEmail.validate("newEmail"); err != nil {
		return err
	}

	if taken, err := s.auth.EmailExists(r.Context(), string(in.NewEmail)); err != nil {
		return err
	} else if taken {
		return apperr.Conflict("EMAIL_TAKEN", "This email address is already in use")
	}
	if err := s.sendCode(r.Context(), auth.PurposeEmailChange, string(in.NewEmail)); err != nil {
		return err
	}
	return ok(w, body{"success": true, "message": "Verification code sent to your new email address."})
}

func (s *Server) emailChangeConfirm(w http.ResponseWriter, r *http.Request) error {
	in, err := decode[struct {
		NewEmail emailAddress
		OTP      otpCode
	}](w, r)
	if err != nil {
		return err
	}
	if err := firstError(in.NewEmail.validate("newEmail"), in.OTP.validate("otp")); err != nil {
		return err
	}

	if err := s.otps.Verify(r.Context(), auth.PurposeEmailChange, string(in.NewEmail), string(in.OTP)); err != nil {
		return err
	}
	if err := s.auth.ChangeEmail(r.Context(), principal(r).ID, string(in.NewEmail)); err != nil {
		return err
	}
	return ok(w, body{"success": true, "message": "Email address updated successfully. Please login again with your new email."})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) error {
	if err := s.auth.Logout(r.Context(), principal(r).ID); err != nil {
		return err
	}
	return ok(w, body{"success": true, "message": "Logged out successfully"})
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) error {
	user, err := s.auth.UserByID(r.Context(), principal(r).ID)
	if err != nil {
		return err
	}
	return ok(w, body{"success": true, "user": user})
}
