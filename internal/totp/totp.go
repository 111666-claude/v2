// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package totp implements the Time-based One-Time Password algorithm defined
// by RFC 6238 (which builds on the HOTP algorithm of RFC 4226) using only
// the Go standard library.
//
// The seed stored for a user is the Base32 encoding of a random 20-byte
// secret. Codes are 6 decimal digits, the time step is 30 seconds and a
// single neighboring step on each side is accepted to tolerate clock skew.
package totp // import "miniflux.app/v2/internal/totp"

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// Digits is the number of digits produced by Miniflux TOTP codes.
	Digits = 6

	// Period is the RFC 6238 time step in seconds.
	Period = 30 * time.Second

	// Skew is the number of time steps accepted before and after the
	// current step to tolerate clock drift between the server and the
	// authenticator application.
	Skew = 1

	// SecretSize is the random seed entropy in bytes (160 bits), matching
	// the RFC 6238 reference vectors and the recommendation of RFC 4226.
	SecretSize = 20

	// Issuer is the default issuer label used in otpauth:// provisioning URIs.
	Issuer = "Miniflux"
)

var (
	// base32NoPadding is the encoding used for secrets exchanged with
	// authenticator applications; padding is omitted because it is optional
	// in otpauth:// URIs and most applications accept both forms.
	base32NoPadding = base32.StdEncoding.WithPadding(base32.NoPadding)
	base32Padding   = base32.StdEncoding
)

// GenerateSecret returns a fresh random TOTP seed encoded as unpadded
// uppercase Base32 (32 characters for a 20-byte seed).
func GenerateSecret() (string, error) {
	secret := make([]byte, SecretSize)
	if _, err := rand.Read(secret); err != nil {
		return "", fmt.Errorf("totp: unable to generate secret: %w", err)
	}
	return base32NoPadding.EncodeToString(secret), nil
}

// DecodeSecret decodes a Base32-encoded seed. Both padded and unpadded
// encodings are accepted, as are lowercase letters and surrounding spaces.
func DecodeSecret(encoded string) ([]byte, error) {
	normalized := strings.ToUpper(strings.TrimSpace(encoded))
	normalized = strings.TrimSpace(normalized)
	if normalized == "" {
		return nil, errors.New("totp: empty secret")
	}

	if decoded, err := base32NoPadding.DecodeString(normalized); err == nil && len(decoded) > 0 {
		return decoded, nil
	}

	if padding := (8 - len(normalized)%8) % 8; padding > 0 {
		normalized += strings.Repeat("=", padding)
	}

	decoded, err := base32Padding.DecodeString(normalized)
	if err != nil {
		return nil, fmt.Errorf("totp: invalid base32 secret: %w", err)
	}
	if len(decoded) == 0 {
		return nil, errors.New("totp: empty secret")
	}
	return decoded, nil
}

// CounterAt returns the RFC 6238 counter (number of 30-second steps since
// the Unix epoch) for the given instant.
func CounterAt(t time.Time) int64 {
	return t.Unix() / int64(Period/time.Second)
}

// HOTP returns the HOTP value (before decimal truncation) for the given
// secret bytes and counter, as defined by RFC 4226.
func HOTP(secret []byte, counter uint64) uint32 {
	var counterBytes [8]byte
	binary.BigEndian.PutUint64(counterBytes[:], counter)

	mac := hmac.New(sha1.New, secret)
	mac.Write(counterBytes[:])
	sum := mac.Sum(nil)

	// Dynamic truncation (RFC 4226 section 5.3).
	offset := int(sum[len(sum)-1] & 0x0f)
	binaryValue := (uint32(sum[offset])&0x7f)<<24 |
		uint32(sum[offset+1])<<16 |
		uint32(sum[offset+2])<<8 |
		uint32(sum[offset+3])

	return binaryValue
}

// CodeForCounter returns the zero-padded TOTP code with the requested number
// of digits for the given secret bytes and counter.
func CodeForCounter(secret []byte, counter uint64, digits int) string {
	if digits <= 0 || digits > 10 {
		digits = Digits
	}
	modulus := uint32(1)
	for i := 0; i < digits; i++ {
		modulus *= 10
	}
	value := HOTP(secret, counter) % modulus
	code := strconv.FormatUint(uint64(value), 10)
	if len(code) < digits {
		code = strings.Repeat("0", digits-len(code)) + code
	}
	return code
}

// Generate returns the 6-digit TOTP code valid at time t for the given
// Base32-encoded seed.
func Generate(encodedSecret string, t time.Time) (string, error) {
	secret, err := DecodeSecret(encodedSecret)
	if err != nil {
		return "", err
	}
	return CodeForCounter(secret, uint64(CounterAt(t)), Digits), nil
}

// GenerateAtCounter returns the code for an explicit counter. It is mainly
// useful for tests and for building provisioning tooling.
func GenerateAtCounter(encodedSecret string, counter int64) (string, error) {
	secret, err := DecodeSecret(encodedSecret)
	if err != nil {
		return "", err
	}
	if counter < 0 {
		return "", errors.New("totp: negative counter")
	}
	return CodeForCounter(secret, uint64(counter), Digits), nil
}

// NormalizeCode strips whitespace and reports whether the input looks like a
// 6-digit decimal code.
func NormalizeCode(code string) string {
	code = strings.TrimSpace(code)
	code = strings.ReplaceAll(code, " ", "")
	return code
}

func validCodeFormat(code string) bool {
	if len(code) != Digits {
		return false
	}
	for _, r := range code {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// IsValidCode reports whether the given code is a well-formed 6-digit TOTP
// code after trimming and removing internal whitespace.
func IsValidCode(code string) bool {
	return validCodeFormat(NormalizeCode(code))
}

// Validate checks a code against the seed at time t. It accepts codes for the
// current step and up to Skew steps on either side. On success it returns the
// counter that matched, which callers can use for replay protection.
func Validate(encodedSecret, code string, t time.Time) (matchedCounter int64, ok bool) {
	code = NormalizeCode(code)
	if !validCodeFormat(code) {
		return 0, false
	}

	secret, err := DecodeSecret(encodedSecret)
	if err != nil {
		return 0, false
	}

	current := CounterAt(t)
	for delta := -Skew; delta <= Skew; delta++ {
		counter := current + int64(delta)
		if counter < 0 {
			continue
		}
		expected := CodeForCounter(secret, uint64(counter), Digits)
		if subtle.ConstantTimeCompare([]byte(expected), []byte(code)) == 1 {
			return counter, true
		}
	}

	return 0, false
}

// ValidateFresh validates a login code and enforces replay protection by
// requiring the matched counter to be strictly greater than lastCounter, the
// counter of the previously accepted code for this user (0 when the seed has
// never been used). Reusing a code, including the code confirmed during
// enrollment, is therefore rejected.
func ValidateFresh(encodedSecret, code string, t time.Time, lastCounter int64) (matchedCounter int64, ok bool) {
	counter, valid := Validate(encodedSecret, code, t)
	if !valid {
		return 0, false
	}
	if counter <= lastCounter {
		return counter, false
	}
	return counter, true
}

// ProvisioningURI builds the otpauth:// URI consumed by authenticator
// applications (Google Authenticator, etc.). account is typically the user
// name; the secret is the unpadded Base32 seed.
func ProvisioningURI(issuer, account, encodedSecret string) string {
	if issuer == "" {
		issuer = Issuer
	}
	label := issuer + ":" + account

	query := url.Values{}
	query.Set("secret", strings.ToUpper(strings.TrimSpace(encodedSecret)))
	query.Set("issuer", issuer)
	query.Set("algorithm", "SHA1")
	query.Set("digits", strconv.Itoa(Digits))
	query.Set("period", strconv.Itoa(int(Period/time.Second)))

	return "otpauth://totp/" + url.PathEscape(label) + "?" + query.Encode()
}
