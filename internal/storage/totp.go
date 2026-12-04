// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage // import "miniflux.app/v2/internal/storage"

import (
	"database/sql"
	"fmt"
	"time"
)

// SetUserTOTPSecret enables TOTP for the given user and stores the confirmed
// Base32 seed. The replay counter starts at zero: it records the counter of
// the last code accepted at login, so the code used for enrollment is not
// burned (a user who confirms enrollment and immediately signs in with the
// current authenticator code is not locked out).
func (s *Storage) SetUserTOTPSecret(userID int64, secret string) error {
	_, err := s.db.Exec(`
		UPDATE users
			SET totp_secret = $2,
			    totp_last_counter = 0,
			    totp_failed_attempts = 0,
			    totp_locked_until = NULL
		WHERE id = $1
	`, userID, secret)
	if err != nil {
		return fmt.Errorf(`store: unable to enable TOTP for user #%d: %v`, userID, err)
	}
	return nil
}

// ClearUserTOTPSecret disables TOTP for the given user and removes every
// piece of TOTP state (seed, replay counter, failure count and lockout).
func (s *Storage) ClearUserTOTPSecret(userID int64) error {
	_, err := s.db.Exec(`
		UPDATE users
			SET totp_secret = NULL,
			    totp_last_counter = 0,
			    totp_failed_attempts = 0,
			    totp_locked_until = NULL
		WHERE id = $1
	`, userID)
	if err != nil {
		return fmt.Errorf(`store: unable to reset TOTP for user #%d: %v`, userID, err)
	}
	return nil
}

// RecordTOTPFailure increments the consecutive failed TOTP verification
// counter for the user and sets the lockout deadline once maxFailures is
// reached. It returns the new failure count and the lock deadline (nil when
// the account is not currently locked). The update is atomic so concurrent
// attempts cannot under-count.
func (s *Storage) RecordTOTPFailure(userID int64, maxFailures int, lockoutDuration time.Duration) (failureCount int, lockedUntil *time.Time, err error) {
	var deadline sql.NullTime
	lockoutSeconds := int64(lockoutDuration / time.Second)

	err = s.db.QueryRow(`
		UPDATE users
			SET totp_failed_attempts = totp_failed_attempts + 1,
			    totp_locked_until = CASE
			        WHEN totp_failed_attempts + 1 >= $2
			        THEN now() + $3 * interval '1 second'
			        ELSE totp_locked_until
			    END
		WHERE id = $1
		RETURNING totp_failed_attempts, totp_locked_until
	`, userID, maxFailures, lockoutSeconds).Scan(&failureCount, &deadline)
	if err != nil {
		return 0, nil, fmt.Errorf(`store: unable to record TOTP failure for user #%d: %v`, userID, err)
	}

	if deadline.Valid {
		lockedUntil = &deadline.Time
	}
	return failureCount, lockedUntil, nil
}

// ConfirmUserTOTPLogin persists the counter of a successfully validated login
// code and clears the failure/lockout state. It returns false when the counter
// was already consumed by a concurrent request (a replay race), in which case
// the login must be refused.
func (s *Storage) ConfirmUserTOTPLogin(userID int64, counter int64) (bool, error) {
	result, err := s.db.Exec(`
		UPDATE users
			SET totp_last_counter = $2,
			    totp_failed_attempts = 0,
			    totp_locked_until = NULL
		WHERE id = $1
		  AND totp_last_counter < $2
	`, userID, counter)
	if err != nil {
		return false, fmt.Errorf(`store: unable to confirm TOTP login for user #%d: %v`, userID, err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf(`store: unable to inspect TOTP confirmation result for user #%d: %v`, userID, err)
	}
	return rowsAffected == 1, nil
}
