// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cli // import "miniflux.app/v2/internal/cli"

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"

	"miniflux.app/v2/internal/storage"
)

// resetTOTP disables TOTP for a user who lost their authenticator device.
// It removes the seed and lockout state and revokes all of the user's web
// sessions, so the account can sign in with its password and enroll again.
// The command never prints or exposes the TOTP seed.
func resetTOTP(store *storage.Storage) {
	username := askUsername()

	user, err := store.UserByUsername(username)
	if err != nil {
		printErrorAndExit(err)
	}
	if user == nil {
		printErrorAndExit(errors.New("user not found"))
	}

	if !user.TOTPEnabled {
		fmt.Printf("TOTP is not enabled for user %q; nothing to reset.\n", user.Username)
		return
	}

	if err := store.ClearUserTOTPSecret(user.ID); err != nil {
		printErrorAndExit(err)
	}

	if err := store.RemoveUserWebSessionsExcept(user.ID, ""); err != nil {
		printErrorAndExit(err)
	}

	fmt.Printf("TOTP reset for user %q. All web sessions were revoked; the user can sign in with their password and set up TOTP again.\n", user.Username)
}

// askUsername prompts for a username on an interactive terminal.
func askUsername() string {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		printErrorAndExit(errors.New("this is not an interactive terminal, exiting"))
	}

	fmt.Print("Enter Username: ")
	username, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		printfAndExit("unable to read username: %w", err)
	}
	return strings.TrimSpace(username)
}
