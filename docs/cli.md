# CLI

The `ermite` binary also drives a running server over its API. Run `ermite <command> --help` for the details of each command.

## Connect to a server

| Setting | Environment | Config file key |
|---|---|---|
| server address | `ERMITE_URL` | `url` |
| token (optional for public reads) | `ERMITE_TOKEN` | `token.cmd`, a command that prints it |

The environment wins over the config file.

```sh
ermite config set url https://git.example.com
ermite config set token.cmd 'pass show ermite/token'
ermite config show [--json]   # path and values
ermite config unset <key>
```

The file holds no secret, only the command that fetches the token (`pass`, `gopass show -o`, `op read`, `secret-tool lookup`, …):

```ini
# ~/.config/ermite/config
url       = https://git.example.com
token.cmd = pass show ermite/token
```

Location: `$XDG_CONFIG_HOME/ermite/config`, `~/Library/Application Support/ermite/config` on macOS, `%AppData%\ermite\config` on Windows. `ERMITE_CONFIG` names another file.

A token sent over plain `http://` to a non-loopback host prints a warning.

### How `token.cmd` runs

- Through `sh -c` (`cmd /C` on Windows), at most once per run, only when a command needs the token.
- It gets your terminal when stdin is one, so pinentry or biometric prompts work.
- It must print the token alone on one line, under 4 KiB, within 60 seconds. On timeout or interrupt it is killed.
- A failure is reported in one line, without the command's output.

It does not run:

- when `ERMITE_TOKEN` is set;
- for `ermite version`, `ermite config` or shell completion;
- when `ERMITE_URL` points to another server than the file's `url` (the call is anonymous; set `ERMITE_TOKEN`);
- when the file or its directory is writable by other users, or owned by another user (not checked on Windows).

## Commands

```sh
ermite repo list | show <name> | create <name> [--description …] [--visibility public]
ermite repo edit <name> [--description …] [--visibility …] [--default-branch …] [--merge-modes …] [--allow-auto-merge] [--archived[=false]] [--issues off|owner|public]
ermite repo delete <name> [--yes]
ermite repo traffic <name> [--range 24h|30d] [--json]

ermite token create <label> [--preset cli|agent|ci|runner] [--scope …] [--repo …] [--branch-prefix …] [--expires 30d]
ermite token list | revoke <id>

ermite mr create <repo> --source <branch> --title … | list <repo> | show <repo> <n> [--diff]   # show prints the mergeability: up to date, behind, conflict
ermite mr comment <repo> <n> -m … [--path … --line N|A-B --side old|new] [--reply <id>] [--approve|--request-changes]
ermite mr resolve <repo> <n> <comment> | edit-comment <repo> <n> <comment> -m … | delete-comment <repo> <n> <comment>
ermite mr ready <repo> <n>                 # removes WIP:/[WIP], needs mr:write
ermite mr merge <repo> <n> --head <id> [--expect-target <branch>] [--mode fast-forward|squash|merge] [--delete-branch] [--ignore-checks] | merge <repo> <n> --head <id> [--expect-target <branch>] --auto [--mode …] | merge <repo> <n> --cancel-auto | close <repo> <n>

ermite issue create <repo> --title … [--body-file PATH|-] | list <repo> [--state open|closed|resolved|all]
ermite issue show <repo> <n> | comment <repo> <n> -m … | close <repo> <n> | resolve <repo> <n> | reopen <repo> <n>
ermite attach <repo> <file>... [--json]   # upload images, print their Markdown links
# issue create|comment and mr create|comment take --attach <file> (repeatable)
# issue show prints `resolved by !N` when a merge resolved it, linked merge requests, and timestamped history interleaved with comments; --json adds closed_by_merge_request, references and events
# mr show lists linked issues (number, state, resolves marker) and their history; --json adds issues and issue_events

ermite run list <repo> [--workflow …] [--branch …] [--status …]
ermite run view <repo> <id> [--attempt n] [--log [--job …]] [--summary]
ermite run watch <repo> <id> [--log] | cancel <repo> <id> | rerun <repo> <id> [--failed]
ermite run artifacts <repo> <id> | download <repo> <id> [--name N]… [--dir D]
ermite workflow run <file> --repo <repo> [--ref …] [-f name=value …]
ermite workflow list <repo> [--json]
ermite workflow disable <repo> <file>    # no event starts a run of it; the file need not exist yet
ermite workflow enable <repo> <file>
ermite runner list | edit <id> --priority N | remove <id>
ermite secret set|list|delete …         # CI secrets (needs ERMITE_SECRETS_KEY)
ermite variable set|get|list|delete …
ermite environment create|list|delete … --repo <repo>

ermite mirror key show | rotate          # SSH key to add to the remote (rotate: owner only)
ermite mirror config [--enabled] [--url …{repo}…] [--cron …] [--all-branches] | config show   # global policy, owner only
ermite mirror add <repo> <url> [--cron …] [--all-branches] | remove <repo> | exclude <repo> | include <repo>
ermite mirror status [repo] | sync <repo>|--all [--force]   # sync --all: one row per repository, exit 1 if any failed

ermite deps list [--repo <repo>] [--json]   # pending dependency updates (Bernard), owner only
ermite deps check <repo>                 # check one repository now
ermite deps open|ignore|snooze <repo>    # open/update the merge request, ignore these versions, hide for 7 days
ermite deps auto <repo> on|off           # Bernard opens the base merge request by itself, or not
ermite deps split <repo> <ecosystem> <name> [--join]   # a dependency's majors in their own batch, or back in their family

ermite journal [--since 24h|7d|2026-10-01|<RFC 3339>] [--repo R] [--kind mr_merged,tag_created,…] [--limit N] [--json]
ermite release pending [repo] [--json]   # repositories with commits after their latest tag

ermite web login                         # one-time sign-in link (60 s)
ermite web logout --all                  # sign every browser out
ermite web passkey list | remove <id>
ermite signing-key show                  # public key of squash and merge commits (server-signed)
ermite oidc rotate-key
ermite watch [repo] [--json]             # follow live events
ermite version                           # client and server versions
ermite completion bash|zsh|fish
```

### Archived repositories

`ermite repo edit <repo> --archived` makes a repository read-only; `--archived=false` unarchives it and restores writes. Archiving needs `repo:admin` and a server with the `repos.archived` feature (`ermite version`).

Archived repositories reject pushes of any ref, new or edited merge requests and issues, comments, merges (including auto-merge), release writes, workflow dispatches and reruns with “repository is archived”. Cron schedules do not fire. Reads, clones and closing existing merge requests or issues remain available. Other repository edits require unarchiving in the same request, which may include other flags.

The web shows an **Archived** badge and hides write actions. `repo show` displays the state; CLI and GitHub repository JSON include `archived`.

### Repository languages

`repo show` prints the top five languages of the default branch (`Go 72.1%, TypeScript 20.3%, …`), and the repository JSON of `repo show` and `repo list` has a `languages` array of `name`, `bytes` and `percent` (`[]` when unknown). The server counts them in the background from file extensions, skipping vendored, generated and documentation paths and files over 1 MiB, and reading at most the first 100,000 files in tree order; when that cuts the tree, `languages_truncated` is true and `repo show` appends ` (partial)`; `.gitattributes` linguist attributes are ignored. It needs the `repos.languages` feature.

### Repository traffic

`repo traffic` prints the views and clones of a repository, with their unique visitors, over 30 days (daily points, the default) or 24 hours (`--range 24h`, hourly points), then the top 10 referrer domains of the last 30 days. Points are UTC and include the current day or hour. Anyone who may read the repository may read its traffic.

A view is a successful page of the repository loaded by a visitor who is not signed in; a clone is a `git-upload-pack` over HTTP (clone or fetch). Bots, told apart by their user agent, are counted apart and shown only in the owner's inbox. A unique visitor is a hash of the client address (IPv6 by /64) and a salt that changes every UTC day and is never stored: no address is kept, and uniques add up visitor-days. Referrers keep the domain only. The web shows the same figures in the repository's About section and on each home page row, as the 30-day sum of daily unique visitors, with each day in the tooltip of the commit curve when the row shows one; the inbox Traffic tab lists every repository.

### Dependency updates

`ermite deps` drives Bernard, which needs a server with the `deps` feature and owner rights. `deps list` shows the pending updates, snoozed repositories included; `--json` prints `repo`, `updates` (`ecosystem`, `name`, `directory`, `current`, `latest`, `kind`, `new`), `checked_at`, `snoozed_until`, `merge_request_number`, `state`, `error` and `run_id`. The table has a `RUN` column with the run applying the updates, or the last one that tried (`-` for none); for a failed one, read its log with `ermite run view <repo> <run> --log`. In the table, STATE shows the queue position (`queued #1` is next) and `adopted` when the branch was changed by hand; REPO reads `<repo> (auto off)` when Bernard does not open the base merge request by itself. `--json` also prints `auto_open`, `split_out` and, per batch, `adopted`, `queue_position`, `branch` and `repro`; `ermite deps --help` lists every field. `deps check <repo>` runs a check now. `deps open` and `deps ignore` read the current list and send it back as the versions you confirm, so a list that changed in between is refused with a failed precondition. `deps open` queues the batch and returns. `deps auto <repo> on|off` enables or disables automatic base MRs at the first check after an opening window (`ERMITE_DEPS_AUTO_OPEN_AT`); `on` queues at once when due. Manual `deps open` does not wait for a window; `deps split <repo> <ecosystem> <name>` gives a dependency's majors their own batch, `--join` puts them back. When the server runs with `ERMITE_DEPS_ENABLED=0`, `deps list` is empty and the other commands answer “Bernard is disabled”. See [Bernard](bernard.md).

On servers advertising `deps.generate`, use `ermite deps generate <repo> --cmd 'go tool templ generate' --paths '**/*_templ.go'` to set the generator (repeat `--paths` for more globs), or `ermite deps generate <repo> --clear` to remove it. Read it back as `generate` (`command`, `paths`) with `ermite deps list --repo <repo> --json`. The command is visible in settings; never put credentials in it. Generators run only in runner-side dependency jobs, not GitHub Actions-only batches.

Generator globs and runner reports exclude `.git`, `.github`, `.gitmodules`, and `.gitattributes` at any depth, regardless of case.

### Activity journal

`ermite journal` lists what happened in the repositories, newest first: merge requests and issues opened, merged or closed, tags created or deleted, releases published and pushes to default branches. Entries are kept 30 days. `--since` defaults to `24h` and takes a duration (`90m`, `7d`, `2w`), a date (midnight UTC) or an RFC 3339 time; `--kind` takes `mr_opened`, `mr_merged`, `mr_closed`, `issue_opened`, `issue_closed`, `tag_created`, `tag_deleted`, `release_published`, `push` (comma-separated or repeated); pages are followed up to `--limit` (default 100). The table shows `WHEN`, `REPO`, `KIND`, `DETAIL`, `ACTOR`. `--json` prints an array of `id`, `kind`, `repo`, `at`, `actor`, `number` (merge request or issue, 0 otherwise), `ref` (tag, pushed branch, or target branch of a merge request), `title`, `commit_count` (pushes, at most 100), `commits_capped`, `commit`, `summary`.

`ermite release pending [repo]` lists the non-archived repositories whose default branch has commits after its nearest tag, for example `ermite-api  4 commits since v0.12.0 (3 days ago)`. Repositories without a tag are left out; counts stop at 500 (`500+`). `--json` prints an array of `repo`, `latest_tag`, `latest_tag_at`, `commits_since`, `commits_capped` (true when the walk stopped at the limit before finding a tag; `commits_since` is then a lower bound), `default_branch`.

Both need a server with the `journal` feature and owner rights or the `journal:read` scope. A token limited with `--repo` sees only its repositories.

### Issues and mirrors

Issues need a server with the `issues` feature and `ermite repo edit <repo> --issues owner` (or `--issues public`, which also opens a moderated form to visitors of a public repository); they are written with the `issue:write` scope. An issue is `open`, `closed` (not resolved), or `resolved`. `issue resolve <repo> <n>` marks an open issue fixed (`issues.resolve` feature); merging a request with `Fixes #N` resolves it too. `issue reopen` accepts closed and resolved issues. History records references, closing, reopening and resolution with the actor and timestamp; removed references keep their history. See [Issues](issues.md).

Mirrors push repositories to a remote over SSH, never forcing. See [Push mirror](mirror.md).

## Releases

Releases need a server advertising the `releases` feature. Published releases follow
repository visibility; drafts are visible only to release writers. Writes need
`release:write` (included in the `cli` token preset); branch-limited tokens cannot
write releases. On an older server the preset drops this scope with a note, while
an explicit `--scope release:write` fails before creating a token. `release:draft`
creates and edits drafts only; it needs the `token.release_draft` feature, with
the same preset/explicit handling.

```sh
ermite release create <repo> <tag> [--title T] [--notes TEXT | --notes-file F] [--target REF] [--draft] [--prerelease] [--latest] [--asset FILE[#LABEL]]… [--json]
ermite release list <repo> [--limit N] [--json]
ermite release view <repo> <tag|id|latest> [--json | --notes]
ermite release edit <repo> <tag|id> [--title T] [--notes TEXT | --notes-file F] [--tag NEW] [--target REF] [--draft | --publish] [--prerelease | --no-prerelease] [--latest]
ermite release delete <repo> <tag|id> [--yes]
ermite release upload <repo> <tag|id> FILE[#LABEL]… [--clobber] [--content-type T]
ermite release download <repo> <tag|id|latest> [--pattern GLOB]… [--name N]… [--dir D]
```

All-digit selectors are release ids; other selectors are tags. `latest` selects
the latest release for view/download. `--latest` pins a release as latest.
Non-draft releases require an existing tag, or `--target` to create one; an
existing tag is never moved. A draft keeps its requested `--target` and
publishes with it; a branch target is resolved at publish time. `--target ''`
clears it; changing a draft's `--tag` or deleting its tag drops it.
`--notes-file -` reads Markdown from standard input.
Edit changes only supplied fields: `--title=''` and `--notes=''` clear them;
`--publish` and `--no-prerelease` clear the corresponding flags.

Create uploads all `--asset` files, then prints the release web URL and id.
Each asset's name is the file basename; an optional `#LABEL` sets its display
label (quote it). Upload accepts multiple file arguments, including shell-expanded
globs. For create, repeat `--asset` for each file. Content type is detected from
the extension, or sniffed from the first bytes; upload's `--content-type` overrides
it. A duplicate name fails with a hint to use `--clobber`. A failed upload after
create leaves the release in place and reports its id.

List defaults to 30 entries and follows server pagination up to `--limit`.
View shows fields, notes and an asset table; `--notes` prints Markdown alone.
Create, list and view support stable JSON (fields are listed in `ermite release --help`).
Delete removes the release and assets, not its Git tag; it asks for confirmation
only on a terminal unless `--yes` is given.

Download defaults to all assets, into `--dir` (default `.`). Repeat `--name` or
quote and repeat `--pattern` to select a union of names and globs. Files are never
overwritten. One interrupted stream is resumed automatically from the bytes
already received; size and SHA-256 digest are verified. Failed or mismatching
downloads are removed. Resume is within the command, not across invocations.

## Output

- `--json` prints stable field names (listed in each `--help`) on `repo list|show|create|edit`, `issue create|list|show|comment|close|resolve|reopen`, `attach`, `token create|list`, `run list|view|cancel|rerun`, `runner list|edit`, `mirror key|config|status`, `deps`, `journal`, `release pending` and `version`.
- `watch --json` prints one object per line. `merge_request_mergeability` events carry `mergeability` (`state`, `behind`, `conflict_paths`…) and print as `repo!n mergeability: behind by 2`.
- For merge or `--auto`, use `--expect-target` with the `target_branch` from the same `mr show --json` as `--head`. Servers advertising `merge_requests.retarget` refuse a target mismatch; older servers ignore the field.
- A merge needs passing checks on the head (no failed, queued or running checks); a head with no checks can merge. `mr merge --ignore-checks` bypasses this, needs `mr:force-merge`, and cannot be combined with `--auto` or `--cancel-auto`. The `cli` preset includes `mr:force-merge`; `agent` does not. Adding `--scope mr:merge` lets an agent merge only with passing checks.
- `mr merge --mode squash|merge` creates a commit signed by the server's own key (generated on first start); the output names its fingerprint, `ermite signing-key show` prints the key. Every mode is allowed by default; `repo edit --merge-modes fast-forward,squash` disables `merge`.
- `mr merge --auto` makes the server merge once CI passed on the head (`repo edit --allow-auto-merge` first); `--cancel-auto` cancels it; both are exclusive with each other and `--auto` with `--delete-branch`. `watch --json` adds `merge_request_auto_merge_enabled`, `merge_request_auto_merge_cancelled` (with `reason`), and `auto` (true) on `merge_request_merged` after an auto-merge. See [Merge requests](merge-requests.md#auto-merge).
- Errors are one line on stderr (`ermite: …`) with exit status 1.
- Shell completion completes repository names from the server.

`ermite mr create` and `ermite mr close` print a confirmation followed by the full
merge request web URL on its own line. With `--json`, merge request objects
(create, show, list, close and merge) include `url` alongside the other fields.

`ermite issue create` prints a confirmation followed by the full issue web URL on its own line
(`issue close` and `issue reopen` do the same). With `--json`, issue objects include `url`.

### Edit issues and merge requests

```sh
ermite issue edit <repo> <number> [--title T] [--body-file PATH|-] [--json]
ermite mr edit <repo> <number> [--title T] [--description-file PATH|-] [--target BRANCH] [--json]
```

Supply at least one edit flag. Omitted fields stay unchanged. Commands print “Edited” and the item URL, or the updated object with `--json`. The scopes are `issue:write` and `mr:write`; servers advertise `issues.edit` and `merge_requests.edit`. `mr edit --target` requires `merge_requests.retarget`.

Edits publish dedicated `issue_edited` and `merge_request_edited` live events, not comment events. `ermite watch` shows the repository, item number and `changed_fields` (`title` or `body` for issues; `title`, `description` or `target_branch` for merge requests); unknown event kinds are ignored.

For issue and merge request creation and editing, `--body-file` and `--description-file` read a file, or stdin with `-` (1 MiB limit). An empty file clears text on edit; omitting the flag on creation leaves the text empty. Inline `--body` and `--description` are not accepted for these commands. Repository descriptions remain inline.

### Attach images

```sh
ermite issue create <repo> --title T [--body-file PATH|-] --attach shot.png [--attach other.png]
ermite mr comment <repo> <n> -m - --attach diff.png < note.md
ermite attach <repo> shot.png [more.png…] [--json]
```

`--attach` on `issue create`, `issue comment`, `mr create` and `mr comment` uploads each
file (PNG, JPEG, GIF or WebP; the server checks the bytes) before anything is created,
then appends its Markdown image link to the body, description or message: one link per
line, after a blank line. The text is checked against its limit (10,000 characters for
issue bodies and comments, 8,000 for merge request descriptions and comments) before the
uploads, and again with the links. A missing file or a refused image fails the command
with the file name. A server without the `attachments` feature fails it before any upload,
with the usual missing-feature message. On any failure nothing is
created except the images already uploaded: their links are printed on stderr after
`ermite: uploaded images, reuse them:`, one per line, to paste into another command.
`ermite attach` uploads and prints one link per file, to paste into `issue edit` or
`mr edit`; `--json` prints the attachments (`id`, `repo`, `name`, `content_type`, `size`,
`created_at`, `url`, `markdown`). It stops at the first failure; the links of the images
already uploaded are printed on stderr. Uploads need `repo:write`, `mr:write` or
`issue:write` on the repository.
