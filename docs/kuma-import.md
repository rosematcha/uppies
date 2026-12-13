# Import from Uptime Kuma

```sh
./uppies import-kuma kuma-snapshot.db
./uppies import-kuma -apply -db uppies.db kuma-snapshot.db
```

Use a consistent SQLite backup of Kuma, or substitute a legacy JSON export (up to 64 MiB). Keep the backup private. It can contain push tokens, HTTP headers, proxy credentials and webhook URLs. Only import a trusted configuration.

The first command validates the configuration in a temporary SQLite database. It prints source monitor IDs, kinds, pause states and totals. It never opens the destination or runs checks.

Stop Uppies and back up its database before using `-apply`. The usual `-db-backend` and `UPPIES_DATABASE_URL` settings select a server database. Opening the destination runs normal schema migrations. The import itself runs in one transaction and requires no existing monitors, pages or alert channels. Accounts and instance settings stay in place.

On startup Uppies checks active targets and serves imported pages publicly. Update push clients to use `/push/{token}`. Check your alert receivers before switching traffic. Uppies sends its own payloads.

## Mapping

The source formats are based on the [Kuma 2.5.12 schema](https://github.com/louislam/uptime-kuma/tree/2.5.12/db) and [1.23.16 JSON export](https://github.com/louislam/uptime-kuma/blob/1.23.16/src/components/settings/Backup.vue). JSON exports omit page layouts and proxy definitions.

| Kuma | Uppies |
| --- | --- |
| Monitor | One global monitor per source ID, even across several pages. Names may repeat. IDs are reassigned. |
| Schedule | Interval, timeout, retries and retry interval. A zero retry interval uses the check interval. Recovery takes one successful check. Automatic incidents start disabled. |
| Active flag | Inactive monitors and children of paused groups start paused. Resuming a group does not resume those children. |
| HTTP and keyword | GET or HEAD, URL, accepted status ranges, headers, TLS verification choice and supported SOCKS proxy. Positive keyword matches require GET. |
| Port and SMTP | TCP, plain SMTP or implicit TLS (SMTPS). |
| Ping and DNS | Single ping, or hostname lookup via the system resolver. Uppies may resolve IPv6 as well as IPv4. |
| Push and group | Original push token, or a flat group with the any-down rule. |
| Tags | Plain names or `name:value`. Colours are omitted. |
| Notifications | Slack, Discord and JSON webhook destinations and per-monitor assignments. |
| Published pages | Slug, title, description, footer, theme, indexing and powered-by settings. Public groups become ordered categories with their monitor placements. |

Unsupported monitor types, nested groups, custom DNS resolvers, STARTTLS, custom HTTP authentication, missing references, incompatible timing and unsupported notification providers abort the import. Unpublished and password-protected pages also abort it. Private groups are excluded.

This transfers configuration only. It omits accounts, history, incidents, maintenance, custom domains, page images and CSS, monitor descriptions, certificate reminder settings, notification styling and instance defaults. Other Kuma-specific fields outside the mapping may be ignored.
