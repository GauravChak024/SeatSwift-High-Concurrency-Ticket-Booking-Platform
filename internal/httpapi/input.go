package httpapi

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/mail"
	"strconv"
	"strings"

	"seatswift/internal/apperr"
)

func check(valid bool, problem string) error {
	if valid {
		return nil
	}
	return apperr.Validation(problem)
}

func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// Input types normalise while decoding, so handlers never see a raw value.

type emailAddress string

func (e *emailAddress) UnmarshalJSON(raw []byte) error {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return apperr.Validation("email: must be a string")
	}
	*e = emailAddress(strings.ToLower(strings.TrimSpace(s)))
	return nil
}

func (e emailAddress) validate(field string) error {
	parsed, err := mail.ParseAddress(string(e))
	valid := err == nil && parsed.Address == string(e) && len(e) <= 255
	if valid {
		_, domain, _ := strings.Cut(string(e), "@")
		valid = strings.Contains(domain, ".")
	}
	return check(valid, field+": Invalid email address")
}

type otpCode string

func (o *otpCode) UnmarshalJSON(raw []byte) error {
	*o = otpCode(strings.TrimSpace(strings.Trim(string(raw), `"`)))
	return nil
}

func (o otpCode) validate(field string) error {
	valid := len(o) == 6
	for _, c := range o {
		valid = valid && c >= '0' && c <= '9'
	}
	return check(valid, field+": must be a 6-digit code")
}

type newPassword string

// bcrypt only reads 72 bytes, so a longer password would be cut silently.
func (p newPassword) validate(field string) error {
	return firstError(
		check(len(p) >= 8, field+": must be at least 8 characters"),
		check(len(p) <= 72, field+": must be at most 72 bytes"),
	)
}

// recordID accepts 42 or "42": the browser reads IDs back from data attributes,
// which are always strings.
type recordID int

func (id *recordID) UnmarshalJSON(raw []byte) error {
	n, err := parseID(strings.Trim(string(raw), `"`))
	if err != nil {
		return apperr.Validation("id: must be a positive whole number")
	}
	*id = recordID(n)
	return nil
}

func parseID(s string) (int, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 1 || n > math.MaxInt32 {
		return 0, fmt.Errorf("invalid id %q", s)
	}
	return int(n), nil
}

func pathID(r *http.Request, name string) (int, error) {
	n, err := parseID(r.PathValue(name))
	if err != nil {
		return 0, apperr.Validation(name + ": must be a positive whole number")
	}
	return n, nil
}
