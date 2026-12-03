// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"miniflux.app/v2/internal/urllib"
	"miniflux.app/v2/internal/validator"
)

// SupportedManifestVersion is the only manifest schema version understood.
const SupportedManifestVersion = 1

// ErrManifestValidation is returned when the manifest content is invalid.
var ErrManifestValidation = errors.New("manifest: validation failed")

// secretFilePermMask rejects group and other access. Protected secret files
// must be readable and writable by the owner only (0600 or stricter).
const secretFilePermMask fs.FileMode = 0o077

// secretsDocument is the on-disk format of the protected credentials file.
type secretsDocument struct {
	Credentials map[string]credentialDocument `json:"credentials"`
}

type credentialDocument struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// Load reads, parses and validates a manifest file. secretsPath points at
// the protected credentials file; it may be empty only when no feed
// references a credential. Every feed URL is normalized in place and the
// normalized form is returned alongside the manifest so callers have a
// single source of truth for the idempotency key.
func Load(manifestPath, secretsPath string) (*Manifest, map[string]Credential, error) {
	manifest, err := readManifest(manifestPath)
	if err != nil {
		return nil, nil, err
	}

	secrets, err := loadSecrets(secretsPath)
	if err != nil {
		return nil, nil, err
	}

	if err := validate(manifest, secrets); err != nil {
		return nil, nil, err
	}

	return manifest, secrets, nil
}

func readManifest(manifestPath string) (*Manifest, error) {
	if manifestPath == "" {
		return nil, errors.New("manifest: no manifest path configured")
	}

	file, err := os.Open(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("manifest: unable to open manifest file: %w", err)
	}
	defer file.Close()

	// DisallowUnknownFields turns typo'd keys into hard errors instead of
	// silently ignoring them.
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()

	var manifest Manifest
	if err := decoder.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("manifest: unable to parse manifest file: %w", err)
	}

	// Reject documents carrying a second JSON value after the manifest.
	var extra json.RawMessage
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, fmt.Errorf("%w: unexpected trailing JSON content", ErrManifestValidation)
		}
		return nil, fmt.Errorf("manifest: unable to parse manifest file: %w", err)
	}

	return &manifest, nil
}

// loadSecrets reads the protected credentials file and enforces owner-only
// permissions so credentials cannot be read by other local users. The
// returned map and any error message never contain the secret values.
func loadSecrets(secretsPath string) (map[string]Credential, error) {
	if secretsPath == "" {
		return map[string]Credential{}, nil
	}

	// Lstat so a symlink pointing at a correctly-protected target cannot
	// hide a world-readable link path.
	fileInfo, err := os.Lstat(secretsPath)
	if err != nil {
		return nil, fmt.Errorf("manifest: unable to stat secrets file: %w", err)
	}
	if fileInfo.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: secrets file must not be a symbolic link", ErrManifestValidation)
	}
	if !fileInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: secrets file must be a regular file", ErrManifestValidation)
	}
	if fileInfo.Mode().Perm()&secretFilePermMask != 0 {
		return nil, fmt.Errorf("%w: secrets file %q must be owner-only (mode 0600), current mode is %04o", ErrManifestValidation, secretsPath, fileInfo.Mode().Perm())
	}

	data, err := os.ReadFile(secretsPath)
	if err != nil {
		return nil, fmt.Errorf("manifest: unable to read secrets file: %w", err)
	}

	var document secretsDocument
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, fmt.Errorf("manifest: unable to parse secrets file: %w", err)
	}

	credentials := make(map[string]Credential, len(document.Credentials))
	for name, credential := range document.Credentials {
		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("%w: secrets file contains an empty credential name", ErrManifestValidation)
		}
		if credential.Username == "" {
			return nil, fmt.Errorf("%w: credential %q has an empty username", ErrManifestValidation, name)
		}
		credentials[name] = Credential{Username: credential.Username, Password: credential.Password}
	}
	return credentials, nil
}

func validate(manifest *Manifest, secrets map[string]Credential) error {
	if manifest.Version != SupportedManifestVersion {
		return fmt.Errorf("%w: unsupported manifest version %d, expected %d", ErrManifestValidation, manifest.Version, SupportedManifestVersion)
	}
	if len(manifest.Users) == 0 {
		return fmt.Errorf("%w: manifest declares no users", ErrManifestValidation)
	}

	seenUsers := make(map[string]bool, len(manifest.Users))
	for i := range manifest.Users {
		user := &manifest.Users[i]
		username := strings.TrimSpace(user.Username)
		if username == "" {
			return fmt.Errorf("%w: user entry #%d has an empty username", ErrManifestValidation, i+1)
		}
		// Miniflux stores usernames in lowercase.
		user.Username = strings.ToLower(username)
		if seenUsers[user.Username] {
			return fmt.Errorf("%w: duplicated username %q in manifest", ErrManifestValidation, user.Username)
		}
		seenUsers[user.Username] = true

		if err := validateUser(user, secrets); err != nil {
			return err
		}
	}
	return nil
}

func validateUser(user *UserSubscriptions, secrets map[string]Credential) error {
	categories := make(map[string]bool, len(user.Categories))
	for i := range user.Categories {
		category := &user.Categories[i]
		title := strings.TrimSpace(category.Title)
		if title == "" {
			return fmt.Errorf("%w: user %q declares a category with an empty title", ErrManifestValidation, user.Username)
		}
		category.Title = title
		key := strings.ToLower(title)
		if categories[key] {
			return fmt.Errorf("%w: user %q declares duplicated category %q", ErrManifestValidation, user.Username, title)
		}
		categories[key] = true
	}

	if len(user.Feeds) == 0 {
		return fmt.Errorf("%w: user %q declares no feeds", ErrManifestValidation, user.Username)
	}

	seenURLs := make(map[string]bool, len(user.Feeds))
	for i := range user.Feeds {
		feed := &user.Feeds[i]
		if strings.TrimSpace(feed.Title) == "" {
			return fmt.Errorf("%w: user %q declares a feed with an empty title", ErrManifestValidation, user.Username)
		}
		feed.Title = strings.TrimSpace(feed.Title)

		if strings.TrimSpace(feed.Category) == "" {
			return fmt.Errorf("%w: feed %q of user %q has no category", ErrManifestValidation, feed.Title, user.Username)
		}
		feed.Category = strings.TrimSpace(feed.Category)
		if !categories[strings.ToLower(feed.Category)] {
			return fmt.Errorf("%w: feed %q of user %q references undeclared category %q", ErrManifestValidation, feed.Title, user.Username, feed.Category)
		}

		normalizedURL, err := NormalizeURL(feed.FeedURL)
		if err != nil {
			return fmt.Errorf("%w: feed %q of user %q: %v", ErrManifestValidation, feed.Title, user.Username, err)
		}
		if seenURLs[normalizedURL] {
			return fmt.Errorf("%w: user %q declares duplicated feed URL %q", ErrManifestValidation, user.Username, normalizedURL)
		}
		seenURLs[normalizedURL] = true
		feed.FeedURL = normalizedURL

		if feed.SiteURL != "" {
			feed.SiteURL = strings.TrimSpace(feed.SiteURL)
			if !urllib.IsAbsoluteURL(feed.SiteURL) {
				return fmt.Errorf("%w: feed %q has an invalid site_url %q", ErrManifestValidation, feed.Title, feed.SiteURL)
			}
		}

		if feed.ProxyURL != "" && !urllib.IsValidProxyURL(feed.ProxyURL) {
			return fmt.Errorf("%w: feed %q has an invalid proxy URL %q", ErrManifestValidation, feed.Title, feed.ProxyURL)
		}

		if feed.CredentialRef != "" {
			if _, ok := secrets[feed.CredentialRef]; !ok {
				return fmt.Errorf("%w: feed %q references unknown credential %q", ErrManifestValidation, feed.Title, feed.CredentialRef)
			}
		}

		if err := validateFeedRules(feed); err != nil {
			return fmt.Errorf("%w: feed %q: %v", ErrManifestValidation, feed.Title, err)
		}
	}
	return nil
}

// validateFeedRules reuses the exact rule validators applied by the HTTP
// API so a manifest cannot persist rules the application would reject.
func validateFeedRules(feed *Feed) error {
	if !validator.IsValidRegex(feed.BlocklistRules) {
		return errors.New("invalid blocklist rule")
	}
	if !validator.IsValidRegex(feed.KeeplistRules) {
		return errors.New("invalid keeplist rule")
	}
	if !validator.IsValidURLRewriteRules(feed.URLRewriteRules) {
		return errors.New("invalid URL rewrite rule")
	}
	if feed.BlockFilterEntryRules != "" {
		if localizedErr := validator.IsValidFilterRules(feed.BlockFilterEntryRules, "block"); localizedErr != nil {
			return fmt.Errorf("%w: %v", ErrManifestValidation, localizedErr.Error())
		}
	}
	if feed.KeepFilterEntryRules != "" {
		if localizedErr := validator.IsValidFilterRules(feed.KeepFilterEntryRules, "keep"); localizedErr != nil {
			return fmt.Errorf("%w: %v", ErrManifestValidation, localizedErr.Error())
		}
	}
	if localizedErr := validator.IsValidRewriteRules(feed.RewriteRules); localizedErr != nil {
		return fmt.Errorf("%w: %v", ErrManifestValidation, localizedErr.Error())
	}
	if localizedErr := validator.IsValidScraperRules(feed.ScraperRules); localizedErr != nil {
		return fmt.Errorf("%w: %v", ErrManifestValidation, localizedErr.Error())
	}
	return nil
}
