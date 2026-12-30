# ermite CLI reference

`ermite <cmd> --help` (`-h`) is authoritative. Shared JSON field lists sit on the parent (`ermite mr --help`, `ermite run --help`). Most commands take `--json`. Issue bodies and MR descriptions come only from a file or stdin (`--body-file`/`--description-file F|-`, 1 MiB); an empty file clears the text on edit ([details](../../docs/cli.md#edit-issues-and-merge-requests)). Errors: one line `ermite: ...` on stderr, exit 1.

## Connection and config

Order: `ERMITE_URL` / `ERMITE_TOKEN` env, then `url` / `token.cmd` in `~/.config/ermite/config` (platform config dir on macOS/Windows; or `$ERMITE_CONFIG`).

- `token.cmd` is a shell command that prints the token (any secret manager). It runs at most once per command, only for the server of the file: with another `ERMITE_URL`, set `ERMITE_TOKEN`. It never runs for `version`, `config` or completion, nor when the file or its dir is writable by others.
- Agents: use `ERMITE_TOKEN` or your own `ERMITE_CONFIG`. Never edit the owner's file, run its `token.cmd` or print its output.

| Command | Notes |
|---|---|
| `config show [--json]` | path, `url`, `token_cmd`; never runs `token.cmd`; warns on bad permissions |
| `config set <url\|token.cmd> <value>` | creates the file (0600), keeps comments; `token.cmd` stored as is |
| `config unset <url\|token.cmd>` | |
| `version [--json]` | client version; with a URL, server version, `features`, `missing_features` |
| `completion bash\|zsh\|fish` | completes repo names (anonymous unless `ERMITE_TOKEN`) |

## Repositories

| Command | Scope | Notes |
|---|---|---|
| `repo list [--json]` | none | public + private you can read |
| `repo show <name> [--json]` | none | |
| `repo traffic <repo> [--range 24h\|30d] [--json]` | public: none; private: `repo:read` | default 30d; UTC hourly/daily series, including the current bucket; top 10 referrers always cover 30d |
| `repo create <name> [--description T] [--topics a,b] [--visibility public\|private]` | `repo:write` | private by default; names `[a-z0-9._-]`, 1-100 |
| `repo edit <name> [flags]` | `repo:admin` | only given flags change |
| `repo delete <name> [-y]` | `repo:admin` | without `-y`, type the name; moved to server trash, no undelete |

`repo edit` flags:
- `--name NEW`: rename with an unrestricted `repo:admin` token (`repo.rename`). The ID and grants stay with the repository. Web and Git URLs of the 32 most recent former names redirect temporarily; RPCs require the current name. Update remotes and OIDC policies before the old name is reused.
- `--description T` / `--topics a,b`: `""` clears (topics: a-z, 0-9, `-`, 1-50 chars, max 20).
- `--visibility public|private` and `--default-branch B` (the branch must exist).
- `--merge-modes fast-forward,squash,merge`: list the modes to keep (all allowed by default).
- `--allow-auto-merge[=false]`.
- `--ci-auto-cancel=true|false` cancels superseded CI runs per workflow and branch (default true); MR runs group per MR, separately from pushes. Explicit workflow concurrency overrides it; tags, schedules and manual dispatches are excluded.
- `--issues off|owner|public`: `public` adds a moderated form for visitors.
- `--archived[=false]` (`repos.archived` feature): read-only. Blocks pushes, MR/issue writes, merges, release writes, dispatches, reruns and crons; reads and closing still work.

JSON: `id` (the stable repository ID, 32 hex characters; never changes, rename included; `repos.id` feature), `name`, `description`, `visibility`, `default_branch`, `created_at`, `pushed_at` (null before first push), `merge_modes`, `allow_auto_merge`, `ci_auto_cancel`, `issues`, `archived`, `languages` (array of `name`, `bytes`, `percent`; `[]` when unknown; `repos.languages` feature), `languages_truncated` (true when the tree was only partly read).

Traffic human output shows views/clones with unique totals, a date/hour table, and referrers. A partial-count warning marks incomplete totals. Traffic JSON: `totals` (`views`, `view_uniques`, `clones`, `clone_uniques`, `partial`), `points` (`start` as RFC 3339 UTC, `counts` with the same count fields), `referrers` (`domain`, `count`). Points are zero-filled, oldest first; empty arrays are `[]`.

Languages come from the default branch head, computed in the background (may lag a push): file extensions only; vendored, generated and docs paths are excluded; files over 1 MiB are skipped; only the first 100,000 files in tree order are read (`repo show` then appends ` (partial)`); `.gitattributes` linguist attributes are ignored. `repo show` prints the top 5.

## Tokens

| Command | Scope | Notes |
|---|---|---|
| `token create <label> [--preset P] [--scope S]… [--repo R]… [--branch-prefix P/]… [--expires 30d\|2w\|12h\|2027-01-31] [--json]` | `token:admin` | secret printed once on stdout; no default scope; never expires by default |
| `token list [--json]` | `token:admin` | no secrets; admin token not listed; REPOS shows `none (repositories deleted)` when every listed repo is gone |
| `token revoke <id>` | `token:admin` | revoking an owner-rights token also signs every browser out |

Presets (add up with `--scope`): `cli` every scope, `mr:force-merge` included (owner's daily use); `agent` `repo:write`, `mr:write` (no verdicts, no force-merge); `ci` `repo:read`; `runner` `runner:register`.

| Scope | Allows |
|---|---|
| `repo:read` | read private repos |
| `repo:write` | push, create repos |
| `repo:admin` | delete, `repo edit`, `workflow enable/disable` |
| `mr:write` | open, comment, reply, edit/delete own notes, resolve, close, mark read, ready |
| `mr:review` | verdicts |
| `mr:merge` | merge, `--delete-branch`, `--auto` |
| `mr:force-merge` | `--ignore-checks` |
| `issue:write` | create, comment, edit, close, resolve, reopen issues |
| `release:write` | release writes (refused for branch-limited tokens) |
| `release:draft` | create drafts, edit never-published drafts and their assets; no publish, delete or change to a once-published release (`token.release_draft` feature) |
| `journal:read` | `journal`, `release pending` |
| `ci:write` | `run cancel/rerun`, `workflow run` |
| `secrets:write` | secrets, variables, environments |
| `runner:register` | runner registration, `runner list/show/pause/resume/edit/remove` (not repo-limited) |
| `token:admin` | tokens |

Rules:
- A token never grants more than its creator. `--repo` limits access to existing repos (default all); create repos first with an unrestricted credential. Reusing a deleted repo’s name does not restore access. Labels up to 100 bytes; `owner`/`root` reserved.
- `--branch-prefix` (up to 8, ending with `/`) limits writes to `refs/heads/<prefix>…`, where it may push, force-push and delete. Any other ref (`main`, tags, notes) refuses the whole push, naming the ref. Such a token cannot create/delete repos, edit settings or mirrors, manage secrets or get owner rights; it merges only into its prefixes and creates tokens only within them.
- Owner rights = admin token, or every scope with no `--repo` and no `--branch-prefix`.
- Agent token: `ermite token create claude --preset agent --scope repo:read --repo <repo> --branch-prefix agent/claude/`.

JSON: `id`, `label`, `scopes`, `repos` (repos that still exist), `repos_restricted` (false = every repo; stays true when all listed repos are deleted), `branch_prefixes`, `expires_at`, `created_at`, `last_used_at`.

## Merge requests

Named by repo and number (`mr show proj 3`). Needs the `merge_requests` feature.

| Command | Scope | Notes |
|---|---|---|
| `mr create <repo> --source B --title T [--target B] [--description-file F\|-]` | `mr:write` | target = default branch; title ≤120; refused if an open MR has the same source/target; prints URL |
| `mr list <repo> [--state open\|merged\|closed\|all]` | none | default `open` |
| `mr show <repo> <n> [--diff] [--since-last-read] [--mark-read]` | `mr:write` for `--mark-read` | commits, files, comments, linked issues, mergeability; `--diff` gives line numbers for comments |
| `mr comment <repo> <n> -m TEXT\|- [--path P --line N\|A-B --side old\|new] [--reply ID] [--approve\|--request-changes]` | `mr:write`; verdicts `mr:review` | Markdown ≤8000; line must be in the diff; deleted file uses old path; `--reply` takes `12`, `#12` or `^12`, no verdict; a verdict needs no message |
| `mr edit <repo> <n> [--title T] [--description-file F\|-] [--target B] [--json]` | `mr:write` | at least one edit flag; text: open or closed, not merged; a target change needs an open MR and `merge_requests.retarget`; it cancels auto-merge if armed |
| `mr edit-comment <repo> <n> <id> -m TEXT\|-` | `mr:write` | own notes, open MR; verdict kept |
| `mr delete-comment <repo> <n> <id>` | `mr:write` | own notes; verdict kept |
| `mr resolve <repo> <n> <id> [--undo]` | `mr:write` | on a thread root; idempotent |
| `mr ready <repo> <n>` | `mr:write` | drops `WIP:`/`[WIP]`; open drafts only |
| `mr close <repo> <n>` | `mr:write` | cannot be reopened; prints URL |
| `mr merge <repo> <n> --head <full-id> [--expect-target B] [--mode M] [--delete-branch] [--ignore-checks]` | `mr:merge` | see below |
| `mr merge <repo> <n> --head <id> [--expect-target B] --auto [--mode M]` / `--cancel-auto` | `mr:merge` | needs CI and `repo edit --allow-auto-merge` |

Merging:
- **Modes.** `fast-forward` (default; target must be an ancestor of the head), `squash` (one commit, target as parent) or `merge` (two parents). Squash and merge must be conflict-free and are signed by the server key. The server never rebases.
- **`--head`.** Must equal the current source head, else the merge is refused: review again. For merge or `--auto`, pass `--expect-target` with the `target_branch` from the same `mr show --json` (an empty value is refused). With `merge_requests.retarget`, a target mismatch also requires another review; older servers ignore the field.
- **Checks.** None failed, queued or running; a head with no checks can merge. `--ignore-checks` needs `mr:force-merge` and cannot be combined with `--auto` or `--cancel-auto`.
- **`--delete-branch`.** Merging tries to retarget children before returning; eligible children do not block deletion. Reverse or duplicate MRs stay. The default branch or another open MR using the source blocks deletion. The server rechecks after merging and keeps the source if it moved or is still in use. JSON `source_branch_deleted` acknowledges the request, not deletion.
- **`--auto`.** The server merges as you once CI settles with at least one passed check and none failing; failing checks or conflicts just wait. Cancelled by a new push, a retarget, a deleted source, a disallowed mode, the setting turned off or lost merge rights. A manual merge supersedes it (`auto=false`, no cancel event); a close cancels it (reason `closed`). JSON `auto_merge` is null unless pending.
- **Mergeability.** `state` `up_to_date`, `behind` (`behind`, `behind_capped`; use squash/merge), `conflict` (`conflict_paths`, `conflict_paths_truncated`) or `checking`. JSON `mergeability` is null unless open.

Verdicts: the latest per author counts. Approvals go stale on a new head; changes requested never do. Verdicts never block a merge. `^N` in notes refers to note N; alone as the first paragraph of a quote (`> ^N`, `>`, `> text`) it shows who wrote it.

JSON: `repo`, `url`, `number`, `title`, `description`, `source_branch`, `target_branch`, `state`, `author`, `created_at`, `updated_at`, `head_id`, `merged_commit_id`, `merge_mode`, `auto_merge`, `auto_merged`. `show` adds `commits`, `diff_base_id`, `stats`, `files` (+`hunks` with `--diff`), `comments`, `verdicts`, `issues`, `issue_events`, `last_read_id`, `last_read_lost`, `mergeability`. Comment: `id`, `author`, `path`, `line`, `start_line`, `side`, `commit_id`, `text`, `resolved`, `reply_to`, `verdict` (`""`, `approve`, `changes_requested`), `created_at`, `edited_at`, `deleted`.

## Issues

They share numbering with MRs. Enable them with `repo edit <repo> --issues owner|public` (default `off`). Needs the `issues` feature. Reads need a public repo or `repo:read`; `issue:write` alone does not grant reading. Writes print a confirmation, then the issue URL.

| Command | Scope | Notes |
|---|---|---|
| `issue create <repo> --title T [--body-file F\|-]` | `issue:write` | title ≤120, body Markdown ≤10000 |
| `issue list <repo> [--state open\|closed\|resolved\|all]` | read | default `open` |
| `issue show <repo> <n>` | read | body, referencing MRs, comments, history; `resolved by !N` |
| `issue comment <repo> <n> -m TEXT\|-` | `issue:write` | plain text ≤10000 |
| `issue edit <repo> <n> [--title T] [--body-file F\|-]` | `issue:write` | at least one flag; pending issues refused |
| `issue close` / `resolve` / `reopen <repo> <n>` | `issue:write` | close = not fixed; resolve = fixed (`issues.resolve` feature); reopen works on both |

Merging an MR whose text names `Fixes #N` resolves issue N. History survives removed references. Edits with identical values keep `updated_at`.

JSON: `repo`, `url`, `number`, `title`, `body`, `state`, `author`, `created_at`, `updated_at`, `comment_count`, `closed_by_merge_request`. `show` adds `comments` (`id`, `author`, `text`, `created_at`), `references` (`number`, `title`, `state`, `closes`) and `events` (`id`, `kind` referenced|closed|reopened|resolved|edited, `issue`, `merge_request`, `merge_request_title`, `closes`, `actor`, `created_at`, `changed_fields`). `mr show` gives `issues` and `issue_events` with the same fields.

## Image attachments

Servers advertising `attachments` accept image uploads through `AttachmentService/UploadAttachment` and serve the returned `/-/attachments/{id}/{name}` URL under current repository visibility.
- `--attach F` (repeatable) on `issue create`, `issue comment`, `mr create`, `mr comment`: uploads each PNG/JPEG/GIF/WebP first and appends its Markdown, one per line after a blank line; works with stdin text; a missing or refused file is named in the error; a server without `attachments` is refused before any upload; the text with the links must fit the limit (checked before and after uploading); on a failure nothing is created except images already uploaded, whose links stderr lists after `uploaded images, reuse them:`.
- `attach <repo> <file>... [--json]` (`repo:write`, `mr:write` or `issue:write`): uploads and prints one Markdown link per file to paste into an edit; `--json` prints an array (`id`, `repo`, `name`, `content_type`, `size`, `created_at`, `url`, `markdown`); stops at the first failure and lists the links already uploaded on stderr.
Discussion Markdown displays only this repository’s attachment images. Images in anonymous issue submissions are not displayed. Markdown files and run summaries display the repository’s own PNG/JPEG/GIF/WebP files (relative or `/root` path), never remote images or SVG. Raw HTML is dropped, except `<p align="center"><img src="docs/logo.png" alt="Logo" width="96"></p>` around such an image, alone between blank lines (`alt`, `width` optional). An image or video alone in its paragraph or list item is captioned with its title, else its alt text of three words or more that is not a file name; a centred image with `width` below 400 is not.

## Releases

Needs the `releases` feature. Reads follow repo visibility; drafts need write access. Writes need `release:write` (not branch-limited) or a CI job with `contents: write`; `release:draft` only manages drafts. Select a release by tag or id; `view` and `download` also accept `latest`.

A write targets the repository originally authorized: if it is replaced under its name meanwhile, the release write answers not found (404) and writes no release data to the new one; re-resolve the repository rather than retrying. The GitHub-compatible API returns 409 on a concurrent change and 503 with `Retry-After` when writes cannot settle.

| Command | Notes |
|---|---|
| `release create <repo> <tag> [--title T] [--notes T\|--notes-file F\|-] [--target REF] [--draft] [--prerelease] [--latest] [--asset FILE[#LABEL]]…` | existing tags never move; `--target` creates a missing tag, under the rules of a push of that tag (a draft keeps it and publishes with it; deleting the tag clears it) |
| `release list <repo> [--limit 30]` | newest first |
| `release view <repo> <tag\|id\|latest> [--notes]` | `--notes` prints only Markdown |
| `release edit <repo> <tag\|id> [--title] [--notes\|--notes-file] [--tag T] [--target] [--draft\|--publish] [--prerelease\|--no-prerelease] [--latest]` | only given fields change; `--target ''` clears a draft's target, a new `--tag` drops it |
| `release delete <repo> <tag\|id> [-y]` | keeps the Git tag |
| `release upload <repo> <tag\|id> FILE[#LABEL]… [--clobber] [--content-type T]` | |
| `release download <repo> <tag\|id\|latest> [--name N]… [--pattern GLOB]… [-D dir]` | never overwrites |
| `release pending [repo]` | non-archived repos with commits after their nearest tag (≤500); owner or `journal:read` |

## CI runs and workflows

Workflows are read from `.github/workflows`. Reading runs needs repo read access. Artifacts always need a token, even on public repos.

| Command | Scope | Notes |
|---|---|---|
| `run list <repo> [--workflow F] [--branch B] [--status queued\|in_progress\|completed] [--limit 20]` | read | Bernard runs: `--workflow bernard/deps` |
| `run view <repo> <id> [--attempt N] [--log\|--summary] [--job ID\|NAME]` | read | jobs, steps, annotations; `--log` raw job logs; `--summary` step-summary Markdown |
| `run watch <repo> <id> [--log] [--interval 2s]` | read | exit 0 on success, 1 otherwise |
| `run cancel <repo> <id>` | `ci:write` | |
| `run rerun <repo> <id> [--failed]` | `ci:write` | new attempt; `--failed` only failed jobs and their dependents |
| `run artifacts <repo> <id>` | token | list, with `used_bytes`/`quota_bytes` |
| `run download <repo> <id> [-n NAME]… [-D dir]` | token | zips extracted; never overwrites |
| `workflow list <repo>` | `repo:read` if private | files on the default branch + disabled ones it lacks |
| `workflow disable <repo> <file>` | `repo:admin` | no event (push, PR, schedule, workflow_run, create, delete, dispatch) starts it; started runs go on; file need not exist (disable before first push); idempotent |
| `workflow enable <repo> <file>` | `repo:admin` | missed events not replayed |
| `workflow run <file> -R <repo> [--ref REF] [-f name=value]…` | `ci:write` | needs a `workflow_dispatch` trigger; refused while disabled |

`<file>` is `release.yml` or `.github/workflows/release.yml`. Branch-limited tokens cannot enable or disable workflows. Workflow JSON: `repo`, `file`, `name`, `state` (`enabled`/`disabled`).

## Secrets, variables, environments

These follow GitHub semantics: `${{ secrets.NAME }}` and `${{ vars.NAME }}`. Each lives in a repo (`-R`), a repo environment (`-R R -e ENV`) or the instance (`--instance`). Precedence: environment > repo > instance. Names are letters, digits and `_`, stored uppercase, cannot start with a digit or `GITHUB_`; values ≤48 KiB.

Writes need `secrets:write`. `--instance` needs a token without `--repo`. Branch-limited tokens are refused, and their runs get no secrets. The server needs `ERMITE_SECRETS_KEY`.

On upgrade, the server needs `ERMITE_SECRETS_KEY` to re-bind stored repository and environment secrets to the repository ID at startup. Replace any secret that no longer opens with `ermite secret set`.

| Command | Notes |
|---|---|
| `secret set [NAME] -R R [-e ENV\|--instance] [-b VALUE \| < file \| -f .env]` | stdin preferred (`-b` shows in `ps`); terminal prompts silently; `-f` reads `NAME=value` lines |
| `secret list -R R [-e ENV\|--instance]` | names + `updated_at` of that scope only; values never shown |
| `secret delete NAME -R R [-e ENV\|--instance]` | |
| `variable set [NAME] … [-b VALUE \| stdin \| -f file]` | same scopes; readable, may appear in logs |
| `variable get NAME …` | prints only the value |
| `variable list …` / `variable delete NAME …` | |
| `environment create NAME -R R` | idempotent; a trusted job also creates it on first use, only in the repository ID recorded for its run |
| `environment list -R R` | |
| `environment delete NAME -R R` | deletes its secrets and variables too |

Dispatch skips jobs whose repository was deleted, replaced, or fenced for deletion. Jobs never receive settings from a replacement repository.

## Runners and OIDC

| Command | Notes |
|---|---|
| `runner list` | `runner:register`; `isolation`, `labels`, `online` (seen in last 2 min), `busy`, `priority`, `paused` |
| `runner show <id\|name> [--json]` | `runner:register`; runner details by ID or name |
| `runner pause <id\|name> [--json]` | `runner:register`; finishes running jobs, takes no new jobs (persisted); needs `ci.runners.manage` |
| `runner resume <id\|name> [--json]` | `runner:register`; resumes a paused runner; needs `ci.runners.manage` |
| `runner edit <id\|name> [--priority N] [--labels a,b] [--json]` | `runner:register`; `--priority` -100 to 100 (`ci.runners.priority`); `--labels` replaces custom labels, empty clears them (`ci.runners.manage`) |
| `runner remove <id>` | token stops at once; a running job ends or fails as lost |
| `oidc rotate-key` | owner; old key stays in JWKS for 24 h; needs `ci.oidc` feature and `ERMITE_SECRETS_KEY` |

A job whose `runs-on` labels match no registered runner (online or offline) fails at once with `no registered runner matches runs-on: [...]`; the other jobs still run. A job that only an offline runner matches stays queued until a runner returns or the queue timeout fails it.

Priority: among eligible runners (polling with a free slot, matching labels and kinds), the highest priority gets the job. A lower one gets it when no eligible higher-priority runner polled recently, or after the job waited `ERMITE_RUNNER_PRIORITY_GRACE` (30 s). A runner is not free once its assigned and running jobs reach the job slots it reports (1 if none).

Jobs with `permissions: id-token: write` get OIDC tokens. The issuer is `<public URL>/-/oidc`. `sub` is name-based (`repo:<owner>/<repo>:…`); `repository_id` is the repository ID (32 hex, as `repo show --json` `.id`), which survives a rename.

In CI, `github.repository_id` (`GITHUB_REPOSITORY_ID`) is that 32-hex ID, not a number; the `id` of repository objects in event payloads and `GET /repos/{owner}/{repo}` is a number derived from it.

## Mirrors

These push to a remote over SSH. Pushes are atomic and never forced or deleting. If the remote refuses any ref, the mirror pauses as diverged. The server needs `ERMITE_SECRETS_KEY`. Host keys are checked strictly against `<data dir>/mirror_known_hosts` unless `ERMITE_MIRROR_ACCEPT_NEW_HOST_KEYS=1` is set. The remote must have a public address (no localhost, no private network).

| Command | Notes |
|---|---|
| `mirror key show` | `authorized_keys` line, e.g. `\| gh ssh-key add - --title "ermite mirror"` |
| `mirror key rotate` | owner; every mirror fails until the new key is on the remotes |
| `mirror config [--url 'git@host:org/{repo}.git'] [--cron '*/15 * * * *'] [--all-branches] [--enabled]` | owner; global policy; UTC cron, ≥5 min apart |
| `mirror config show` | owner |
| `mirror add <repo> <url> [--cron C] [--all-branches]` | per-repo override, works with the policy off |
| `mirror exclude <repo>` / `mirror include <repo>` | leave / rejoin the global policy |
| `mirror remove <repo>` | drop the override |
| `mirror status [repo]` | all repos = owner; `state` disabled, ok, failing, paused |
| `mirror sync <repo>\|--all [--force]` | waits ~8 s, then reports queued; `--force` skips the no-op check and throttle, lifts a pause, never force-pushes |

By default the default branch and all tags are pushed; `--all-branches` pushes every branch.

## Bernard (dependency updates, owner only)

Bernard checks daily for updates to Go modules, GitHub Actions, and npm `dependencies`/`devDependencies` (npm, pnpm, Yarn v1.22+, Bun; workspaces included; Yarn Berry is not supported because its installs can run repository code; see `docs/bernard.md`). Go detection includes consecutive newer `/vN` and `gopkg.in/*.vN` module paths (up to five probes, stopping at the first missing path). It skips archived repos and versions younger than the cooldown.

Updates come in batches, one MR each: the base batch (patch and minor, branch `bernard/deps`) and one batch per major family (`major:<ecosystem>:<family>`, e.g. an npm scope, an Actions owner, `golang.org/x/`; branch `bernard/deps-major/<slug>-<hash>`). A dependency without a family, or split out, has its own major batch.

| Command | Notes |
|---|---|
| `deps list [--repo R]` | pending updates per batch (BATCH column: `base` or the key), snoozed included |
| `deps check <repo>` | check now; prints every batch |
| `deps open <repo> [--batch KEY]` | open/update the batch MR |
| `deps ignore <repo> [--batch KEY]` | ignore the batch’s pending versions |
| `deps snooze <repo>` | hide the whole repo for `ERMITE_DEPS_SNOOZE` |
| `deps auto <repo> on\|off` | Enable/disable automatic base MRs at the first check after an opening window (`ERMITE_DEPS_AUTO_OPEN_AT`, default `0 6 * * 1`, UTC); `on` queues at once when due |
| `deps split <repo> <ecosystem> <name> [--join]` | a dependency's majors in their own batch; `--join` puts them back in the family; refused while a batch it changes is applying or queued |
| `deps generate <repo> --cmd COMMAND --paths GLOB [--paths GLOB ...] [--json]` or `deps generate <repo> --clear` | set or clear the generator for runner-side dependency jobs only (not GitHub Actions-only batches); requires a runner with `deps.generate`. Read `generate` (`command`, `paths`) with `deps list --repo <repo> --json` |

Generator globs and runner reports exclude `.git`, `.github`, `.gitmodules`, and `.gitattributes` at any depth, regardless of case.

All `deps` subcommands take `--json`. A write to a repository that is gone returns not found; if it was replaced under the same name, the CLI reports the conflict and tells you to try again.

`--batch` takes the BATCH column of `deps list`; it defaults to `base`. `open` and `ignore` require pending updates in the selected batch. In the table STATE reads `queued #N` (1 = next) and `adopted`; REPO reads `<repo> (auto off)`. JSON: `batches` (`key`, empty = base; `updates`; `state`: idle, queued, drafted, applying or failed; `error`; `run_id`; `merge_request_number`; `outdated`; `adopted`; `queue_position`; `branch`; `repro`), `auto_open`, `split_out` (`ecosystem`, `name`); updates have `new_name` for Go path majors. Top-level `updates`, `state`, `run_id`, `merge_request_number` describe the base batch.

`open` queues the batch and returns: by-hand batches go first, at most `ERMITE_DEPS_CONCURRENCY` runs at once; automatic ones also wait for waiting workflow jobs. For Go/npm the queue pushes a draft MR (`WIP:`, manifest bump only, no CI on it), then the runner's commit on top marks it ready and CI runs. A failed run keeps the draft with the failure and local repro commands (`repro`); no CI runs. Automatic MRs (`ERMITE_DEPS_AUTO_OPEN`, `deps auto`) cover the base batch only, never majors, and a failed batch needs changed versions and the next window for an automatic retry. Each repository uses a window once, even if nothing is due; this survives restarts. Between windows, outdated MRs stay unchanged and merged MRs are not replaced. Manual `open` works anytime.

To finish a failed draft, push the fix to its branch: the batch becomes `adopted`, Bernard never rewrites it (`open` is refused) until the MR is merged or closed.

`open` needs a registered runner with Bernard’s configured label and all required kinds: `deps`, plus `deps.gomod-path-majors` for import-path majors or `deps.npm` for npm updates. Capabilities are learned when the runner polls; otherwise the batch fails with `no runner supports <kind> updates` and no run starts.

npm updates preserve the range operator and exact manifest formatting; only the existing root lockfile may also change, and new `package-lock.json`/`npm-shrinkwrap.json` resolutions must come from `https://registry.npmjs.org/` (pnpm, Yarn and Bun lockfiles are not checked: review them). Unsupported specs (including git and workspace references), packages the registry lookup fails for, and roots whose `packageManager` differs from their lockfile are skipped. Bun git dependencies fail in the runner.

`open` and `ignore` send back the list they read and are refused if it changed meanwhile. An `outdated` MR holds other versions than the batch or was built from other current versions; `open` rebuilds it. The Go MR lists versions Go raised or removed under "Also changed by Go"; a refused report fails the run. Failed run logs: `run view <repo> <run_id> --log`.

The web Dependencies page (`/-/deps`) shows one dependency row per batch, with an outdated badge; Open/Ignore target that row, Snooze stays repo-wide.

## Activity journal

`journal [--since 24h|7d|2w|2026-10-01|RFC3339] [--repo R] [--kind K,…] [--limit 100]` lists entries newest first, kept 30 days. Kinds: `mr_opened`, `mr_merged`, `mr_closed`, `issue_opened`, `issue_closed`, `tag_created`, `tag_deleted`, `release_published`, `push` (default branch). It needs owner rights or `journal:read` and the `journal` feature. Use it to catch up since your last session. JSON: `id`, `kind`, `repo`, `at`, `actor`, `number`, `ref`, `title`, `commit_count` (≤100), `commits_capped`, `commit`, `summary`.

## Events

`watch [repo] [--json]` runs until interrupted, reconnects and resumes after the last event. `watch <repo>` ends with "not found" when the repository is deleted or you can no longer read it. `--json` prints NDJSON with `id`, `time`, `type` and the fields below.

| Type | Fields |
|---|---|
| `repo_created`, `repo_updated` | `repo`, `repository` |
| `repo_renamed` | `repo`, `repository`, `old_name` when visible; restart an old-name watch under the new name |
| `repo_deleted` | `repo` |
| `pushed` | `repo`, `ref_updates` (`ref`, `old_id`, `new_id`; empty = created/deleted) |
| `merge_request_opened`, `_merged`, `_closed` | `repo`, `merge_request`; merged has `auto` (true for an auto-merge) |
| `merge_request_auto_merge_enabled`, `_cancelled` | `repo`, `merge_request`; cancelled has `reason` |
| `merge_request_mergeability` | `repo`, `number`, `mergeability` (on change) |
| `comment_added`, `_edited`, `_deleted`, `_resolved` | `repo`, `number`, `comment` (`verdict` set on verdict notes) |
| `issue_edited`, `merge_request_edited` | `repo`, `number`, `changed_fields` |
| `mirror_failed` | `repo`, `state`, `failure_class` |
| `mirror_recovered` | `repo` |
| `gap` | events were lost: reload the state |

Unknown types are skipped.

## Signing keys

| Command | Notes |
|---|---|
| `signing-key show [--public-key\|--allowed-signers]` | server key that signs squash/merge commits; no token needed |
| `signing-key trust list` | trusted keys, builtin first |
| `signing-key trust add --format ssh\|gpg --title T --email E… <file\|->` | owner; 1-10 emails |
| `signing-key trust remove <id>` | owner; builtin key cannot be removed |

A pushed commit shows verified when a trusted key signs it for the committer's email. To verify locally: `signing-key show --allowed-signers >> ~/.config/git/allowed_signers`, then `git config gpg.ssh.allowedSignersFile` to that file.

## Web sign-in

These need owner rights.

| Command | Notes |
|---|---|
| `web login` | one-time link (~1 min); session lasts 7 days after the last visit, 30 days max; it is a secret, never paste it |
| `web logout --all` | ends every browser session and pending login link; tokens unaffected; run it after rotating the admin token |
| `web passkey list` | `id`, `name`, `created_at`, `last_used_at`, `synced` |
| `web passkey remove <id>` | also signs every browser out |

Passkeys need an https (or localhost) public URL with a host name, not an IP; otherwise `passkey list` fails with "passkeys are not available on this server". Adding one needs a browser at `/-/passkeys`. Agents do not use passkeys.

The web index remembers grid or list view in the browser. The eye counts unique visitors over 30 days. The CI icon links to checks for the default branch head. The theme switch is in the header. The logo follows the selected theme.

## Server

`serve` is configured by env only:
- Required: `ERMITE_DATA_DIR`, `ERMITE_PUBLIC_URL`, `ERMITE_ADMIN_TOKEN` (≥32 chars).
- Common: `ERMITE_ADDR` (`:7341`), `ERMITE_PPROF_ADDR` (off; loopback `host:port` for `/debug/pprof/`), `ERMITE_TRUSTED_PROXIES` (CIDRs or self), `ERMITE_OWNER`, `ERMITE_GIT` (git ≥2.45), `ERMITE_GIT_READER` (`cli` if reads look wrong), `ERMITE_SECRETS_KEY`, `ERMITE_LOG_LEVEL`, `ERMITE_LOG_FORMAT`, `ERMITE_COMMITTER_NAME`/`_EMAIL`.
- Anonymous traffic per client: `ERMITE_ANON_RATE_LIMIT` (2 requests/s; `0` disables), `ERMITE_ANON_RATE_BURST` (60 requests), `ERMITE_ANON_WATCH_MAX` (4 concurrent RPC/web event streams combined; `0` disables).
- Families: `ERMITE_CI_*`, `ERMITE_RUNNER_PRIORITY_*`, `ERMITE_DEPS_*`, `ERMITE_S3_*`, `ERMITE_RELEASE_*`, `ERMITE_MIRROR_ACCEPT_NEW_HOST_KEYS` (opt-in TOFU for mirror SSH host keys; default strict).

Full list: `docs/configuration.md` in the ermite repo.

Owner web pages (signed-in owner only, all repositories): `/-/inbox` lists only what awaits a decision (issues to moderate, failed dependency batches, non-draft merge requests whose checks passed or have none, releases due); `/-/work` open merge requests and issues; `/-/activity` queued/running CI, unreleased-commit notices grouped by release urgency (Release due, Soon, collapsed Nothing urgent) and journal entries, window `?range=24h|7d` (default `24h`); `/-/deps` dependency batches (when Bernard is on); `/-/insights` traffic (when recorded), window `?range=24h|30d` (default `24h`).
