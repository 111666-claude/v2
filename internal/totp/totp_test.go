// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package totp

import (
	"encoding/base32"
	"strings"
	"testing"
	"time"
)

// rfc6238Seed is the ASCII seed used by the RFC 6238 Appendix B reference
// vectors ("12345678901234567890"), used directly as the HMAC key.
var rfc6238Seed = []byte("12345678901234567890")

// rfc6238Vectors are the SHA-1, 8-digit reference codes from RFC 6238
// Appendix B (Table 1) at the fixed Unix timestamps, using the ASCII seed
// "12345678901234567890" as the HMAC key. The six-digit column is the
// zero-padded remainder modulo 10^6 used by Miniflux.
var rfc6238Vectors = []struct {
	name       string
	unixTime   int64
	counter    int64
	eightDigit string
	sixDigit   string
}{
	{"t=59", 59, 1, "94287082", "287082"},
	{"t=1111111109", 1111111109, 37037036, "07081804", "081804"},
	{"t=1111111111", 1111111111, 37037037, "14050471", "050471"},
	{"t=1234567890", 1234567890, 41152263, "89005924", "005924"},
	{"t=2000000000", 2000000000, 66666666, "69279037", "279037"},
	{"t=20000000000", 20000000000, 666666666, "65353130", "353130"},
}

func TestRFC6238ReferenceVectorsSHA1EightDigits(t *testing.T) {
	for _, vector := range rfc6238Vectors {
		t.Run(vector.name, func(t *testing.T) {
			got := CodeForCounter(rfc6238Seed, uint64(vector.counter), 8)
			if got != vector.eightDigit {
				t.Fatalf("RFC 6238 vector mismatch: got %q, want %q (counter %d)", got, vector.eightDigit, vector.counter)
			}

			// CounterAt must derive the same step counter from the timestamp.
			if counter := CounterAt(time.Unix(vector.unixTime, 0).UTC()); counter != vector.counter {
				t.Fatalf("CounterAt(%d) = %d, want %d", vector.unixTime, counter, vector.counter)
			}
		})
	}
}

func TestRFC6238SixDigitCodesAtFixedTimes(t *testing.T) {
	// Miniflux uses the same seed encoded as unpadded Base32; Generate must
	// decode it and produce the last six digits of the 8-digit reference code.
	encodedSeed := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(rfc6238Seed)

	for _, vector := range rfc6238Vectors {
		t.Run(vector.name, func(t *testing.T) {
			got, err := Generate(encodedSeed, time.Unix(vector.unixTime, 0).UTC())
			if err != nil {
				t.Fatalf("Generate returned an error: %v", err)
			}
			if got != vector.sixDigit {
				t.Fatalf("6-digit code mismatch at %d: got %q, want %q", vector.unixTime, got, vector.sixDigit)
			}

			counterCode, err := GenerateAtCounter(encodedSeed, vector.counter)
			if err != nil {
				t.Fatalf("GenerateAtCounter returned an error: %v", err)
			}
			if counterCode != vector.sixDigit {
				t.Fatalf("GenerateAtCounter(%d) = %q, want %q", vector.counter, counterCode, vector.sixDigit)
			}
		})
	}
}

func TestValidateAcceptsFixedVectorAndRejectsWrongCode(t *testing.T) {
	encodedSeed := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(rfc6238Seed)
	fixedTime := time.Unix(1111111111, 0).UTC() // counter 37037037 -> 6-digit "050471"

	if counter, ok := Validate(encodedSeed, "050471", fixedTime); !ok || counter != 37037037 {
		t.Fatalf("expected the fixed vector code to validate at its own step, got counter=%d ok=%v", counter, ok)
	}

	// A wrong code (different digit) must be rejected.
	if _, ok := Validate(encodedSeed, "050472", fixedTime); ok {
		t.Fatal("a code differing by one digit must not validate")
	}
	if _, ok := Validate(encodedSeed, "123456", fixedTime); ok {
		t.Fatal("an unrelated code must not validate")
	}

	// Malformed codes are rejected without error.
	for _, bad := range []string{"", "12345", "1234567", "abcdef", "------"} {
		if _, ok := Validate(encodedSeed, bad, fixedTime); ok {
			t.Fatalf("malformed code %q must not validate", bad)
		}
	}

	// Whitespace inside or around a copied code is tolerated.
	if _, ok := Validate(encodedSeed, " 050 471 ", fixedTime); !ok {
		t.Fatal("a code with surrounding/internal spaces should be normalized and accepted")
	}
}

func TestValidateAcceptsClockSkewWindow(t *testing.T) {
	encodedSeed := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(rfc6238Seed)
	// t=59 is inside counter 1; the previous step (counter 0) code is accepted
	// with Skew=1 even though it belongs to t=29..58.
	now := time.Unix(59, 0).UTC()

	previousStepCode, err := GenerateAtCounter(encodedSeed, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := Validate(encodedSeed, previousStepCode, now); !ok {
		t.Fatal("the code of the previous time step should be accepted within the skew window")
	}

	nextStepCode, err := GenerateAtCounter(encodedSeed, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := Validate(encodedSeed, nextStepCode, now); !ok {
		t.Fatal("the code of the next time step should be accepted within the skew window")
	}

	// Two steps away is outside the window.
	farCode, err := GenerateAtCounter(encodedSeed, 3)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := Validate(encodedSeed, farCode, now); ok {
		t.Fatal("a code two steps away must be rejected")
	}
}

func TestValidateFreshRejectsReplay(t *testing.T) {
	encodedSeed := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(rfc6238Seed)
	fixedTime := time.Unix(1234567890, 0).UTC() // counter 41152263 -> "005924"
	code := "005924"

	// First use with no prior counter succeeds and returns the matched counter.
	counter, ok := ValidateFresh(encodedSeed, code, fixedTime, 0)
	if !ok || counter != 41152263 {
		t.Fatalf("first use should succeed, got counter=%d ok=%v", counter, ok)
	}

	// Replaying the exact same code after the counter was persisted fails.
	if _, ok := ValidateFresh(encodedSeed, code, fixedTime, counter); ok {
		t.Fatal("reusing an already accepted code (replay) must be rejected")
	}

	// A code matched at or below the stored counter is always a replay,
	// even if it is inside the skew window.
	olderCode, err := GenerateAtCounter(encodedSeed, counter-1)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ValidateFresh(encodedSeed, olderCode, fixedTime, counter); ok {
		t.Fatal("a code from an older step must be rejected after that counter was seen")
	}

	// A genuinely newer code succeeds after the reset (counter cleared to 0).
	newerCode, err := Generate(encodedSeed, fixedTime.Add(30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	newCounter := CounterAt(fixedTime.Add(30 * time.Second))
	if _, ok := ValidateFresh(encodedSeed, newerCode, fixedTime.Add(30*time.Second), counter); !ok {
		t.Fatalf("the next step code should succeed after the previous counter, code=%s counter=%d", newerCode, newCounter)
	}
}

func TestGenerateSecretRoundTrip(t *testing.T) {
	secret, err := GenerateSecret()
	if err != nil {
		t.Fatalf("GenerateSecret returned an error: %v", err)
	}
	if len(secret) != 32 {
		t.Fatalf("expected a 32-character unpadded Base32 secret (20 bytes), got %d characters: %q", len(secret), secret)
	}
	if strings.ContainsAny(secret, "=") {
		t.Fatalf("generated secret should not contain padding: %q", secret)
	}
	decoded, err := DecodeSecret(secret)
	if err != nil {
		t.Fatalf("DecodeSecret failed for generated secret: %v", err)
	}
	if len(decoded) != SecretSize {
		t.Fatalf("decoded secret length = %d, want %d", len(decoded), SecretSize)
	}

	// Two generated secrets must differ (randomness sanity check).
	other, err := GenerateSecret()
	if err != nil {
		t.Fatal(err)
	}
	if secret == other {
		t.Fatal("GenerateSecret produced the same secret twice")
	}

	// Padded and lowercase variants decode to the same bytes.
	padded := base32.StdEncoding.EncodeToString(decoded)
	upper, err := DecodeSecret(padded)
	if err != nil {
		t.Fatalf("padded secret should decode: %v", err)
	}
	if string(upper) != string(decoded) {
		t.Fatal("padded Base32 secret decoded to different bytes")
	}
	lower, err := DecodeSecret(strings.ToLower(secret))
	if err != nil {
		t.Fatalf("lowercase secret should decode: %v", err)
	}
	if string(lower) != string(decoded) {
		t.Fatal("lowercase Base32 secret decoded to different bytes")
	}

	if _, err := DecodeSecret("not a valid secret!!"); err == nil {
		t.Fatal("invalid Base32 should return an error")
	}
}

func TestProvisioningURI(t *testing.T) {
	uri := ProvisioningURI("Miniflux", "alice", "JBSWY3DPEHPK3PXP")
	if !strings.HasPrefix(uri, "otpauth://totp/Miniflux:alice?") {
		t.Fatalf("unexpected provisioning URI prefix: %s", uri)
	}
	for _, expected := range []string{
		"secret=JBSWY3DPEHPK3PXP",
		"issuer=Miniflux",
		"algorithm=SHA1",
		"digits=6",
		"period=30",
	} {
		if !strings.Contains(uri, expected) {
			t.Errorf("provisioning URI %q missing %q", uri, expected)
		}
	}
}
