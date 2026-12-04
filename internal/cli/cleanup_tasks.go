// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cli // import "miniflux.app/v2/internal/cli"

import (
	"log/slog"
	"time"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/integration/webhook"
	"miniflux.app/v2/internal/metric"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

// timeNow is a variable so tests can use a fixed clock.
var timeNow = time.Now

func runCleanupTasks(store *storage.Storage) {
	if nbWebSessions, err := store.CleanOldWebSessions(config.Opts.CleanupRemoveSessionsInterval()); err != nil {
		slog.Error("Unable to clean old web sessions", slog.Any("error", err))
	} else {
		slog.Info("Sessions cleanup completed",
			slog.Int64("web_sessions_removed", nbWebSessions),
		)
	}

	archiveEntries(store, model.EntryStatusRead, config.Opts.CleanupArchiveReadInterval())
	archiveEntries(store, model.EntryStatusUnread, config.Opts.CleanupArchiveUnreadInterval())

	if nbIcons, err := store.CleanupOrphanIcons(); err != nil {
		slog.Error("Unable to clean orphan icons", slog.Any("error", err))
	} else {
		slog.Info("Orphan icons cleanup completed",
			slog.Int64("orphan_icons_removed", nbIcons),
		)
	}
}

// archiveEntries deletes entries older than the given interval. When a cleanup webhook is
// configured, eligible entries are announced to the webhook first and only successfully
// announced entries are deleted. Entries whose announcement fails are kept and retried on
// the next cleanup run; announced entries are never sent again.
func archiveEntries(store *storage.Storage, status string, interval time.Duration) {
	if interval < 0 {
		return
	}

	startTime := timeNow()
	webhookURL := config.Opts.CleanupArchiveWebhookURL()
	webhookEnabled := webhookURL != ""
	olderThan := startTime.Add(-interval)

	if webhookEnabled {
		notifyEntriesPendingCleanup(store, webhookURL, status, olderThan)
	}

	rowsAffected, err := store.ArchiveEntries(status, olderThan, config.Opts.CleanupArchiveBatchSize(), webhookEnabled)
	if err != nil {
		slog.Error("Unable to archive entries",
			slog.String("entry_status", status),
			slog.Any("error", err),
		)
		return
	}

	slog.Info("Archiving entries completed",
		slog.Int64(status+"_entries_archived", rowsAffected),
	)

	if config.Opts.HasMetricsCollector() {
		metric.ArchiveEntriesDuration.WithLabelValues(status).Observe(time.Since(startTime).Seconds())
	}
}

// notifyEntriesPendingCleanup announces to the cleanup webhook the entries eligible for
// deletion that have not been announced yet, and marks the successfully announced ones.
func notifyEntriesPendingCleanup(store *storage.Storage, webhookURL, status string, olderThan time.Time) {
	entries, err := store.EntriesPendingCleanupWebhook(status, olderThan, config.Opts.CleanupArchiveBatchSize())
	if err != nil {
		slog.Error("Unable to fetch entries pending cleanup webhook notification",
			slog.String("entry_status", status),
			slog.Any("error", err),
		)
		return
	}

	if len(entries) == 0 {
		return
	}

	notifiedEntryIDs := sendCleanupWebhookEvents(webhook.NewClient(webhookURL, config.Opts.CleanupArchiveWebhookSecret()), entries)
	if len(notifiedEntryIDs) == 0 {
		return
	}

	if err := store.MarkEntriesCleanupWebhookNotified(notifiedEntryIDs, timeNow()); err != nil {
		slog.Error("Unable to mark entries as notified to the cleanup webhook", slog.Any("error", err))
	}
}

// sendCleanupWebhookEvents announces each entry to the cleanup webhook and returns the IDs
// of the entries successfully announced. Failed entries are left unannounced so that the
// next cleanup run retries them.
func sendCleanupWebhookEvents(client *webhook.Client, entries model.Entries) []int64 {
	notifiedEntryIDs := make([]int64, 0, len(entries))
	for _, entry := range entries {
		if err := client.SendEntryCleanupWebhookEvent(entry); err != nil {
			slog.Warn("Unable to send cleanup webhook event, entry kept for the next cleanup run",
				slog.Int64("entry_id", entry.ID),
				slog.Any("error", err),
			)
			continue
		}
		notifiedEntryIDs = append(notifiedEntryIDs, entry.ID)
	}
	return notifiedEntryIDs
}
