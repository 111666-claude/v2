// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"errors"
	"log/slog"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/manifest"
	"miniflux.app/v2/internal/storage"
)

// syncSubscriptions loads and applies the administrator-managed
// subscription manifest. It is used both by the explicit CLI command and by
// the startup hook. Report contents are credential-free; only redacted feed
// URLs and field names are ever logged.
func syncSubscriptions(store *storage.Storage) error {
	manifestPath := config.Opts.SubscriptionManifestPath()
	if manifestPath == "" {
		slog.Info("Subscription manifest sync skipped: SUBSCRIPTION_MANIFEST_PATH is not configured")
		return nil
	}

	secretsPath := config.Opts.SubscriptionManifestSecretsFile()
	loadedManifest, secrets, err := manifest.Load(manifestPath, secretsPath)
	if err != nil {
		// Load errors never contain secret values: loadSecrets redacts them
		// by construction, but avoid printing wrapped file contents anyway.
		slog.Error("Subscription manifest sync aborted before any database change", slog.Any("error", err))
		return err
	}

	syncer := manifest.NewSyncer(store)
	report, err := syncer.Apply(loadedManifest, secrets)
	if err != nil {
		if errors.Is(err, manifest.ErrUserNotFound) {
			slog.Error("Subscription manifest sync aborted: target user does not exist, no changes were committed", slog.Any("error", err))
		} else {
			slog.Error("Subscription manifest sync failed and was fully rolled back", slog.Any("error", err))
		}
		return err
	}

	logManifestReport(report)
	return nil
}

func logManifestReport(report *manifest.Report) {
	slog.Info(report.Summary())

	for _, change := range report.Changes {
		attrs := []slog.Attr{
			slog.String("kind", change.Kind),
			slog.String("username", change.Username),
		}
		if change.Category != "" {
			attrs = append(attrs, slog.String("category", change.Category))
		}
		if change.FeedURL != "" {
			attrs = append(attrs, slog.String("feed_url", change.FeedURL))
		}
		slog.LogAttrs(context.Background(), slog.LevelInfo, "Subscription manifest change", attrs...)
	}

	for _, drift := range report.Drifts {
		attrs := []slog.Attr{
			slog.String("kind", drift.Kind),
			slog.String("username", drift.Username),
			slog.Any("fields", drift.Fields),
		}
		if drift.Category != "" {
			attrs = append(attrs, slog.String("category", drift.Category))
		}
		if drift.FeedURL != "" {
			attrs = append(attrs, slog.String("feed_url", drift.FeedURL))
		}
		slog.LogAttrs(context.Background(), slog.LevelWarn, "Subscription manifest drift: manually edited row left untouched", attrs...)
	}
}
