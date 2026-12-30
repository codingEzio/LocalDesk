## ADR-001 | 2026-12-29 | Manage localdesk-web through Z-Platform

Keep the web and API units separate with the original storage paths.
Exercise atomic JSON writes using a disposable directory.

Keep app.toml as the primary declaration. Run just test for the local
checks and zp doctor localdesk-web before delivery. Clean preserves
generated platform files in a dated backup.
