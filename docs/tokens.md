# Tokens

```sh
ermite token create <label> [--preset …] [--scope …] [--repo …] [--branch-prefix …] [--expires 30d]
ermite token list
ermite token revoke <id>
```

The secret is printed once. Presets and `--scope` add up (`issue:write` lets a token write issues). The full scope list is in [`skills/ermite/CLI.md`](../skills/ermite/CLI.md). `mr:review` lets a token give a merge request verdict (`--approve`, `--request-changes`); the `cli` preset includes it, the `agent` preset does not. A token created before `mr:review` existed lacks it: recreate it with `--preset cli` using the root token or from a signed-in owner web session (an old token lacking `mr:review` cannot grant it), then replace the stored CLI secret and revoke the old token to keep the owner's rights.

`--repo` names must already exist. Create repositories with an unrestricted credential before issuing a repository-limited token. A token grants access to the repository itself, not to another repository created later under the same name. When upgrading older storage, limits for missing repositories are dropped; if none survive, the token grants access to no repositories (public reads remain available).

| Preset | For |
|---|---|
| `cli` | every scope, the owner's daily use |
| `agent` | `repo:write`, `mr:write`; add `--scope journal:read` to let an agent read the activity journal |
| `ci` | `repo:read` |
| `runner` | `runner:register`: a runner host. It can read the code and secrets of every repository, so give it only to runners you operate |

## Release publishing

`release:write` permits creating, editing and deleting releases and their assets;
it is included in the `cli` preset, not `agent` or `ci`. Private repository reads
also need `repo:read`. Branch-limited tokens cannot write releases, even with
that scope. CI jobs publish using their job token with `contents: write` under
`permissions`, not a stored-token scope. See [releases](releases.md).

`release:draft` only submits drafts: it creates draft releases, edits drafts
that stay drafts (title, notes, tag, target) and uploads, replaces or deletes
their assets. It cannot publish, unpublish or delete a release, nor touch a
release that was ever published or its assets, even after deleting its tag
turned it back into a draft; those answer forbidden (REST 403). Releases stored
before this scope existed count as published. It sees the drafts of the
repositories it can read. Pair it with a trusted publisher holding
`release:write`, which can also create `release:draft` tokens. It needs the
`token.release_draft` server feature; the `cli` preset includes it, and owner
rights need it like every scope.

## Activity journal

`journal:read` lets a token read the activity journal and the unreleased commits
(`ermite journal`, `ermite release pending`) of every repository, private ones
included; with `--repo`, only of those repositories. It grants no other read.
The `cli` preset includes it. Owner rights need every scope, `journal:read`
included: on upgrade, the server adds it to stored tokens that held every other
scope with no repository or branch limit, so they keep those rights.

## Branch-limited tokens

For an AI agent that should propose changes, not publish them:

```sh
ermite token create claude --preset agent --scope repo:read --repo myrepo --branch-prefix agent/claude/
```

`--branch-prefix` is repeatable (up to 8), each ending with `/`.

The token **can**:

- push, force-push and delete branches under its prefixes;
- open, comment on and close merge requests; with `mr:review`, give verdicts;
- with `issue:write`, open, comment on, close and reopen issues of the repositories where they are enabled;
- with `mr:merge`, merge into a branch under its prefixes;
- read CI runs, logs and checks; with `ci:write`, cancel and re-run runs of its own branches;
- create tokens whose prefixes lie within its own.

The token **cannot**:

- push any other ref (`main`, other branches, tags, notes). The whole push is refused and the message names the ref;
- create, delete or configure a repository, its mirror included;
- create, edit or delete releases or upload assets;
- open web sessions or get owner rights, even with every scope;
- manage runners, even with `runner:register`;
- get trusted CI runs (no secrets). See [CI trust](ci.md#trust).

`ermite token list` shows a `branches` column (`all` when unlimited); `--json` has `branch_prefixes`.
