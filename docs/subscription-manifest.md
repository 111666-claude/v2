# Administrator-managed subscription manifest

The subscription manifest lets an operator declare, in one validated JSON
file, the categories and feeds that team accounts must contain. Miniflux
applies the manifest idempotently:

- it can run on every startup (`SUBSCRIPTION_MANIFEST_SYNC_ON_START=1`) or on
  demand with `miniflux -sync-subscriptions`;
- feeds are matched by **normalized URL** and categories by
  **case-insensitive title**, so restarting the sync never creates
  duplicates;
- subscriptions that are absent from the manifest are **kept**, not deleted;
- a row edited by hand is reported as **drift** and is never overwritten
  silently;
- the whole apply runs in **one transaction** — an invalid manifest or a
  mid-flight database failure leaves no partial changes.

## Configuration

| Variable | Purpose |
| --- | --- |
| `SUBSCRIPTION_MANIFEST_PATH` | Path to the manifest JSON file. Empty disables the feature. |
| `SUBSCRIPTION_MANIFEST_SECRETS_FILE` | Path to a protected credentials file (mode `0600`, no symlink). Required only when feeds use `credential_ref`. |
| `SUBSCRIPTION_MANIFEST_SYNC_ON_START` | `1` applies the manifest at startup, before serving traffic. A failed sync aborts startup. |

The CLI flag `-sync-subscriptions` applies the manifest once and exits.

## Manifest format

```json
{
  "version": 1,
  "users": [
    {
      "username": "team-news",
      "categories": [
        { "title": "Engineering", "hide_globally": false },
        { "title": "News" }
      ],
      "feeds": [
        {
          "title": "Miniflux releases",
          "feed_url": "https://github.com/miniflux/v2/releases.atom",
          "site_url": "https://github.com/miniflux/v2",
          "category": "Engineering",
          "disabled": false,
          "crawler": false,
          "credential_ref": "github"
        },
        {
          "title": "World news",
          "feed_url": "https://news.example.org/rss",
          "category": "News",
          "disabled": true
        }
      ]
    }
  ]
}
```

### Validation rules

- `version` must be `1`.
- Usernames must exist in the database and are matched case-insensitively.
  An unknown user fails the whole run before any write.
- Every feed references a category declared in the same user block.
- `feed_url` must be an absolute `http(s)` URL. It is normalized before use:
  the scheme and host are lowercased, default ports (`80`/`443`) and
  fragments are removed, and surrounding whitespace is trimmed. Query
  parameters are preserved because they often identify a feed.
- URLs must not embed credentials (`https://user:pass@host/...` is rejected);
  feed credentials come exclusively from the secrets file.
- Duplicate normalized URLs, duplicate categories, and duplicate usernames
  are rejected.
- Rule fields reuse the same validators as the HTTP API, so the manifest
  cannot persist regex, rewrite, scraper, or filter rules the application
  would otherwise refuse.
- Unknown JSON fields make the document invalid, so a typo cannot be ignored
  silently.

### Feed fields

`title`, `feed_url`, and `category` are required. Optional fields mirror the
feed attributes available through the API: `site_url`, `disabled`,
`crawler`, `ignore_http_cache`, `allow_self_signed_certificates`,
`fetch_via_proxy`, `hide_globally`, `disable_http2`, `no_media_player`,
`ignore_entry_updates`, `user_agent`, `cookie`, `scraper_rules`,
`rewrite_rules`, `blocklist_rules`, `keeplist_rules`,
`block_filter_entry_rules`, `keep_filter_entry_rules`, `urlrewrite_rules`,
`proxy_url`, and `credential_ref`.

## Credentials file

Credentials never live in the manifest itself. A separate, owner-only file
maps names to username/password pairs, and feeds reference them by name:

```json
{
  "credentials": {
    "github": { "username": "deploy-bot", "password": "token-value" }
  }
}
```

The file must be a regular file (symlinks are rejected) with mode `0600` or
stricter. Secret values are stored in the feed row for the refresher but are
never printed in sync logs: reports contain only field names and the
normalized, userinfo-free feed URLs.

## Sync report and drift

Each run logs a summary and one line per decision. The change kinds are:

- `category-created`, `feed-created` — the row did not exist and was created;
- `category-adopted`, `feed-adopted` — a matching unmanaged row already
  existed; it is left as-is and becomes managed;
- `category-updated`, `feed-updated` — the manifest changed and no manual edit
  was detected, so the new desired state was applied;
- `category-skipped`, `feed-skipped` — the row already matches the manifest;
- `category-released`, `feed-released` — the row left the manifest; it is
  kept in the database but is no longer managed.

A `manual-*-edit` drift means the live row differs from the state the
manifest last applied. The row is left untouched and the differing field
names are listed. Revert the manual change to let the next sync apply the
manifest value again.
