// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"testing"
	"time"
)

func TestParseShareExpiration(t *testing.T) {
	for _, test := range []struct {
		name      string
		value     string
		timezone  string
		want      time.Time
		wantError bool
	}{
		{
			name:     "datetime-local in UTC",
			value:    "2026-12-03T10:30",
			timezone: "UTC",
			want:     time.Date(2026, time.December, 3, 10, 30, 0, 0, time.UTC),
		},
		{
			name:     "datetime-local in the user timezone",
			value:    "2026-12-03T10:30",
			timezone: "Europe/Paris",
			want:     time.Date(2026, time.December, 3, 9, 30, 0, 0, time.UTC),
		},
		{
			name:     "datetime-local with an invalid timezone falls back to UTC",
			value:    "2026-12-03T10:30",
			timezone: "Not/AZone",
			want:     time.Date(2026, time.December, 3, 10, 30, 0, 0, time.UTC),
		},
		{
			name:     "explicit RFC 3339 offset wins",
			value:    "2026-12-03T10:30:00+02:00",
			timezone: "America/New_York",
			want:     time.Date(2026, time.December, 3, 8, 30, 0, 0, time.UTC),
		},
		{
			name:      "date only",
			value:     "2026-12-03",
			wantError: true,
		},
		{
			name:      "empty value",
			value:     "",
			wantError: true,
		},
		{
			name:      "garbage",
			value:     "next week",
			wantError: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseShareExpiration(test.value, test.timezone)
			if test.wantError {
				if err == nil {
					t.Fatalf("Expected an error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if !got.Equal(test.want) {
				t.Fatalf("Got %v, want %v", got.UTC(), test.want)
			}
		})
	}
}
