# Changelog

All notable changes to the ErgoTime server are documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). Versions are tagged `v*` on GitHub. That tag builds the Linux x86_64 binary and attaches it to a GitHub release. The release page shows this file's section for that version.

## [Unreleased]

## [1.3.0] - 2026-12-20

### Added

- The monthly report chooses its month from a year and month list.
- The monthly report can correct a report in place. Start, stop, project, and comment are edited on the day row and saved on that same report. A comment can be changed while the month is invoiced. The time and the project stay as they are until the month is unmarked.

### Fixed

- Saving a comment, and leaving the clocks unchanged, keeps the stored start and stop, including leftover seconds. Changing a clock still requires a whole minute and a length of at least one minute.
- A desktop save that still names an older sequence is stored when it is the same report with a later stop. The same clocks with a different comment stay a conflict. The installed client kept the short copy's sequence, so saving the longer interval was refused and the conflict flag came back.

## [1.2.0] - 2026-12-06

### Fixed

- The timesheet list, the PDF, the project totals, and marking a month invoiced all follow the signed-in user. An admin may pass `user_id`, the same way the monthly report does. A PDF no longer includes another user's hours, and marking invoiced no longer flags every user.
- Editing only a comment keeps the day's split of hours across projects. Changing the length moves the difference onto that report's project. The split is removed when a project would go negative. A month marked invoiced rejects a change to the billed time. A comment can still be edited.
- A batch of reports is one transaction. A later report that the server rejects does not leave the earlier ones stored. An update does not clear a delete. An update that names an older sequence is refused when the report on the server is different, and accepted when it is the same body sent again.
- Two closed reports for the same user can no longer overlap. A report that ends when the next one starts is still allowed. An open report is not treated as covering the whole day. Two saves of the same user at the same moment wait for each other, so both cannot store the same interval. Reports that already overlap are left as they are.
- The report sync ignores a max-age filter. The cursor is a sequence number, and a date filter made the client skip rows and then move past them.
- The timesheet PDF's decimal hours add up to the month total. Each line is rounded from its minutes, and the last summary line absorbs the difference.
- A report pushed by the desktop client is stored for the signed-in user. An admin account no longer keeps a client-supplied user id, which left the report off that user's monthly report.

### Added

- Report and timesheet tests run against PostgreSQL. A local `go test` starts a throwaway database with podman. The development database is not used.
- `ergotime-server --version` prints the server version. The same string is on the sign-in page, beside the name in the header, and in the `version` field of `GET /healthz`. A clean checkout of the tag `vX.Y.Z` prints `X.Y.Z`. Any other build appends `+` and the git SHA-1, and `.dirty` when the worktree has changes.

### Changed

- The monthly report opens with a short table of customers. Each name jumps to that customer's section. Customer sections use a colored heading so neighboring customers are easier to tell apart.
- The timesheet PDF writes the period as year-month, such as 2026-10. Its project summary shows each amount as hours and minutes and as decimal hours, and leaves out projects with no time in the month. Project names in the day table use the regular font.

## [1.1.0] - 2026-11-25

### Changed

- Sync protocol is 3. `/healthz` advertises `3`. Creating or updating a report requires a start and stop on a minute boundary (seconds 0) and a length of at least one minute. A report that starts at 12:20 ends at 12:21:00. An open report may omit stop. Reports already stored are left as they are until the next edit. The report form drops seconds and refuses a length under one minute.
- The server handles requests only after the `start` subcommand. The command is `ergotime-server --config <file> start`. `--config`, `-c`, and the older `-config` still name the file. Without `start` the process prints usage and exits.
- The Customers page opens sorted by name. A customer's projects open with active projects first, then inactive projects, each group sorted by name.
- Report instants are stored and compared in UTC. A time with no zone is read as UTC. A month in the monthly report and the timesheet is the calendar month in the viewer's timezone: the browser sends that zone, or the server uses the timezone saved on the user. An empty profile timezone follows the browser. Clocks on screen are converted only for display.
- A time report belongs to a customer. It can carry several project comments on the same start and stop. The timesheet counts that interval once. Until time is moved, the whole interval is billed on the report's project.
- The timesheet PDF uses the same day table as the monthly report: Start, Stop, Project, Comment, Length. Every report on a day lists every project named that day. The length is that project's share of the day, shown once, on the report that names it. The PDF no longer repeats a project name in the header. Start, stop, and length sit at the top of the row.
- The monthly report lists each day the same way: project, then that project's comment, with several projects kept on one interval. Its summary by project, and the PDF summary, list every active project for that customer, including projects with no time in the month (shown as 00:00). Shared intervals stay on the day list and are not a "Several projects" row in that summary. An inactive project appears there only when it has time of its own.
- PDF export, moving time between projects, and invoice marking live on the monthly report. The Timesheets page redirects there.
- Moving time between projects changes only the length billed to each project for that day. Start, stop, and comment stay on the report. The lengths add up to the day's worked time. A day with one project has nothing to move. A move onto the same project is refused.
- Each report on a day lists every project named on that day. A project with no comment on that report has an empty comment and no length. The length is shown once, on the first report that names that project.

### Added

- `/healthz` advertises `protocol`, the desktop sync contract. It is 3. Bump it when an older client would misread this server or this server would reject that client.
- Example Caddyfile for the reverse HTTPS proxy (`deploy/caddy-ergotime.Caddyfile`).
- One project per customer can be marked as the default. Setting a new default clears the previous one. New time reports preselect that project when the customer is chosen.
- `install.py --server user@host` builds the linux/amd64 binary, copies it to `/opt/ergotime2/bin/ergotime-server`, and restarts the systemd service. The config stays at `/etc/ergotime/config.yaml`.

## [1.0.0] - 2026-11-09

First release of the Go server. It replaces the Python Flask server. PostgreSQL remains the database.

### Added

- HTTP API on Go and Echo, with GORM against PostgreSQL.
- Vue 3 single-page admin UI (Vite, Vue Router, Pinia, PrimeVue), embedded in the release binary. The same process serves the API and the UI.
- Users stored in PostgreSQL, with bcrypt passwords. A bootstrap admin is created on first start when the users table is empty (`admin` / `admin` until it is changed).
- Customers, projects under a customer (optional cost center and free-text unit), and reports.
- Incremental report sync at `/api/report/sync/:seq`, scoped to the authenticated user, for the desktop client.
- Monthly report aggregation in the UI, and per-customer timesheet PDF export with project reallocation and invoice status.
- Authentication by an httpOnly JWT cookie, a Bearer token, or HTTP Basic (the desktop client uses Basic). Admin-only routes for user and catalog management.
- Security headers (CSP, HSTS, `X-Frame-Options`, nosniff), a CORS allowlist, a login rate limit, and a 1 MiB body limit.
- Health endpoints `/healthz` and `/readyz`.
- Example nginx and systemd units, plus a debug config and a Docker Compose Postgres service for local development.
- GitHub Actions workflow that tests the server, builds the Vue UI, and produces a `linux/amd64` binary on every push to `main` and on every `v*` tag. A tag also publishes a GitHub release.

### Fixed

- A JWT cookie or Bearer token is accepted only while that user still exists and is active. Admin rights are read from the database on each request, so deactivating a user or removing admin takes effect before the token expires.

### Changed

- The admin UI is Vue and PrimeVue instead of the Flask pages.
- Session auth for the browser is a JWT in an httpOnly cookie. API clients authenticate with HTTP Basic or Bearer.
- The production deploy is one static binary with the UI embedded, instead of a Python WSGI process and a separate static tree.

### Removed

- The Python Flask application, its Jinja templates, and the bundled Bootstrap and w2ui assets.
