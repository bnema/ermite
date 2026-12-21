# Blob storage

Release assets and CI artifact contents share one blob store. Metadata stays in
`$ERMITE_DATA_DIR/kv`; Git repositories and CI logs stay on local disk.

With no `ERMITE_S3_BUCKET`, objects live under
`$ERMITE_DATA_DIR/blobs/objects/`. Directories are private (0700), files 0600.
Back up the entire data directory while the server is stopped. With S3, back up
both the data directory and the bucket prefix consistently.

## S3-compatible storage

Create a bucket yourself, then configure ermite. All examples use explicit keys:

```sh
export ERMITE_S3_BUCKET=forge-assets
export ERMITE_S3_PREFIX=ermite/blobs
export ERMITE_S3_ACCESS_KEY_ID_FILE=/run/secrets/s3-id
export ERMITE_S3_SECRET_ACCESS_KEY_FILE=/run/secrets/s3-secret
```

Select the endpoint and signing region for your provider:

| Service | `ERMITE_S3_ENDPOINT` | `ERMITE_S3_REGION` | `ERMITE_S3_FORCE_PATH_STYLE` |
|---|---|---|---|
| AWS S3 | unset (SDK resolves from region) | bucket region, e.g. `eu-west-1` | `0` |
| Scaleway | `https://s3.fr-par.scw.cloud` | `fr-par` | `0` |
| Cloudflare R2 | `https://<account-id>.r2.cloudflarestorage.com` | `auto` | `0` |
| MinIO (compose network) | `http://minio:9000` | `us-east-1` | `1` |

Any S3-compatible endpoint implementing the subset below can be used. There is
no ambient AWS credential chain: `AWS_*`, shared credential files and instance
roles are not consulted. Region and both keys are required with a bucket.
Each key supports `_FILE`; direct value and file are mutually exclusive.

On startup, ermite probes the store (disk write probe; S3 `HeadBucket`, falling
back to `ListObjectsV2` with one key on 403). Failure stops startup and names
`ERMITE_S3_BUCKET`. Success logs `blob store ready`, never credential values.
The S3 probe checks reachability/read permission, not every write permission.

Grant access to objects under the configured prefix: put, get/head, delete,
list, and create/upload/complete/abort/list multipart uploads. On AWS these are
`s3:PutObject`, `s3:GetObject`, `s3:DeleteObject`,
`s3:AbortMultipartUpload`, `s3:ListMultipartUploadParts` on the object resource,
and `s3:ListBucket`, `s3:ListBucketMultipartUploads` on the bucket resource.
Constrain listing to the prefix where supported. ermite never creates buckets or
calls bucket administration APIs (policy, ACL, tagging, lifecycle, versioning).
The client uses checksums only when required, not automatic CRC32 on every PUT.

Downloads are relayed through ermite with repository authorization and Range
support: no redirects or presigned URLs. Multipart uploads use 8 MiB parts.
The daily sweep removes unreferenced blobs and unfinished uploads older than
24 hours. Release metadata with a missing blob is removed only after two sweeps.
MinIO lists unfinished uploads only for an exact object key, so the sweep does
not see them there; MinIO removes them itself (`stale_uploads_expiry`, 24 hours
by default).

## Backend changes

Legacy artifacts under `$ERMITE_DATA_DIR/ci/artifacts` remain readable until
expiry; there is no automatic copy. New artifacts and all release assets use the
currently selected backend. **Do not switch backends with live blob-backed data**:
records identify blobs, not their backend. Switching disk to S3, changing bucket
or prefix, or switching back makes earlier blob-backed contents unavailable.
Keep the selected backend stable, or arrange a complete offline copy yourself.

## Development compose

Disk (no MinIO services):

```sh
ERMITE_S3_BUCKET= docker compose up
```

MinIO provisioning must finish before the forge starts its probe:

```sh
docker compose --profile s3 up -d minio
docker compose --profile s3 run --rm minio-init
ERMITE_S3_BUCKET=ermite ERMITE_S3_ENDPOINT=http://minio:9000 \
ERMITE_S3_REGION=us-east-1 ERMITE_S3_ACCESS_KEY_ID=minioadmin \
ERMITE_S3_SECRET_ACCESS_KEY=minioadmin ERMITE_S3_FORCE_PATH_STYLE=1 \
ERMITE_S3_PREFIX=dev/ docker compose --profile s3 up ermite
```

Console: <http://localhost:9001>, development credentials `minioadmin` /
`minioadmin`. The init service creates `ermite` and `ermite-test`; only that
provisioning service has bucket creation duties. For Scaleway or another external
service, use the same environment variables with its existing bucket, endpoint,
region and keys, and `docker compose up ermite` without the profile. These are
development settings; never use the placeholder admin token or MinIO keys in
production.

## Repository keys by ID (schema 18)

Per-repository keys are named by the repository ID, not its name:
`<prefix><scope>/...`, where `<scope>` is `@<repository ID>`. `repo/<name>`
stays the index from a name to its repository record, so renaming rewrites only
the name keys (see [Repository names](#repository-names)). Each write stays on
the repository it first read.

The upgrade moves every key under a name to its scope. Schema 17 marks a store
whose keys may be partly moved: the upgrade resumes from there after a crash,
and older builds refuse it, as they refuse schema 18. Back up the stopped
server's data before upgrading; rollback requires restoring that backup.

The sections below name per-repository keys with `<scope>`.

## Repository names

A repository's name is an index to its ID:

- `repo/<name>`: the repository record, which holds its name and ID.
- `repoid/<scope>`: the current name of the repository. It reserves the ID.
- `repodel/<scope>`: the deletion fence. While it exists, the repository
  takes no write and no rename.
- `rename/<former name>`: the ID of the repository that had the name before a
  rename. After A→B→C, `rename/A` and `rename/B` hold the same ID.
- `renamedfrom/<scope>`: the former names that point to the repository, oldest
  first, one per line. A repository keeps its 32 most recent former names. A
  rename past that drops the oldest name and its `rename/` key.

A rename rewrites only these keys, in one batch, and removes the `rename/` key
of the name it takes with its `renamedfrom/` entry. A creation removes them
after its Git directory is published, so a creation rolled back before then
keeps the redirect. If that removal fails, the key stays on the live name; a
live name always wins over it, and a later rename or Delete cleans it up. Delete removes the repository's `rename/` keys and its
`renamedfrom/` key. These keys need no
schema change: older builds do not read them. Older builds also leave them
behind, so a `rename/` key resolves to nothing unless its name is free and in
the `renamedfrom/` list of a live repository.

## Repository directories by ID (schema 20)

Each bare repository lives in `$ERMITE_DATA_DIR/repos/@<repository ID>.git`, and
a deleted one goes to `trash/@<repository ID>-<unix>.git`. On startup, before
serving, ermite moves each `repos/<name>.git` of a known repository to its ID
and logs each move. Schema 19 marks a move in progress: the next start finishes
it, and older builds refuse schemas 19 and 20. Startup moves the other
repositories, then stops and names both paths of every repository that has
both directories, and the path of every `repos/<name>.git` that is not a
directory (a file, a symlink); keep one directory of each, or replace or remove
the entry, by hand. Other entries of
`repos/` and the old trash entries are left as they are. Back up the whole
stopped `$ERMITE_DATA_DIR` (`kv/`, `repos/` and `trash/`) before upgrading;
going back to an older build requires restoring that backup.

## CI secrets

CI secrets use AES-GCM with `ERMITE_SECRETS_KEY`. The associated data (AAD)
includes the secret name and scope: `i` for the instance, `r/@<repository ID>`
for a repository, or `e/@<repository ID>/<environment key>` for an environment.
The environment key is lowercased and path-escaped. Repository names are not
part of the binding.

After the schema 18 key migration, startup re-seals repo and environment
secrets that still use name-based AAD. It preserves their update timestamps,
skips already re-sealed secrets, and warns by scope and name if a secret cannot
be opened. Instance secrets are unchanged. The pass resumes after interruption
and writes `meta/secrets-by-id` last to mark the pass complete. Secrets that
fail both bindings stay stored but are unavailable to jobs. Once the pass
completes, startup does not retry them; replace them with `ermite secret set`.
Without `ERMITE_SECRETS_KEY`, startup leaves the marker unset if repo or
environment secrets exist; otherwise it marks the pass complete.

## Issue history (schema 8)

Issue events are protobuf `IssueEvent` records under
`isev/<scope>/<issue:010d>/<seq:010d>`. Sequences are dense, per-issue and
1-based. Events naming a merge request are copied verbatim to
`mrev/<scope>/<mr:010d>/<issue:010d>/<seq:010d>` in the same atomic batch as
the issue update or link diff. Issue history is read in sequence order; MR
history is ordered by timestamp, then issue and sequence (at most 500 rows).
Each issue retains at most 500 events; further events are silently dropped
without preventing state or link updates. Removing a link preserves history;
deleting its repository removes both prefixes.

Schema 8 adds the resolved issue state and migrates closed issues with a
nonzero `closed_by_merge_request` to resolved, without changing timestamps,
open indexes, or creating retroactive events. The migration and schema bump
are atomic and idempotent. Like token upgrades, this uses a single batch
(16 MiB limit, typically over 10k issue records). Older builds refuse schema 8.

## Dependency runs (schema 11)

Bernard's dependency records live under `dpend/<scope>`. `run_id` links the run
that is applying the updates, or the last one that tried; `run_updates` is the
snapshot of every update that run commits. A `CIJob` of a dependency run carries
`deps` (the updates the runner applies).

Schema 11 fails the records that were applying (their job lived in memory) with
"interrupted by an upgrade: open the merge request again", cuts the error of the
failed ones to its first line and drops the old job id. The migration and the
schema bump share one batch and are idempotent. Older builds refuse schema 11.

The optional `generate` field in `RepoDeps` stores a repository’s generator command and allowed path globs in the same `dpend/@<repoID>` record. No migration is needed; absent means unset.

## Languages (`lang/`)

The language breakdown of a repository is a protobuf record under `lang/<scope>`:
the default-branch commit it was computed from, the algorithm version, the
creation time of the repository and the bytes per language. It is derived data:
a background worker recomputes it after a push to the default branch and for
every repository at startup, and deleting the repository removes it. There is
no schema bump; a build without this key ignores it.

## Traffic (`traffic/`)

Repository traffic lives under two prefixes, written in batches by a background
recorder:

- `traffic/a/<scope>/<d|h>/<UTC time>`: the counts of a day (`d`, kept 90 days)
  or an hour (`h`, kept 48 hours) and, for days, up to 50 referrer domains.
- `traffic/u/<scope>/<d|h>/<UTC time>/<v|c>/<hash>`: one empty key per unique
  visitor of a bucket, for views (`v`) or clones (`c`), at most 10,000 per
  bucket; beyond, the bucket is marked partial.

A pruner runs every hour: it deletes expired buckets and drops unique markers
1 hour after their bucket ends (the counts stay in the aggregate). Deleting the
repository removes both prefixes. Hits admitted before the repository's
creation time are dropped, so a recreated repository never inherits the traffic
of the old one. There is no schema bump; a build without these keys ignores
them.

## Activity journal (`journal/`)

Each journal entry is a protobuf record under
`journal/<time><sequence>/<repository name>`, kept 30 days. The key holds the
name the repository had when the entry was written; the record also holds the
repository ID, and the inbox matches an entry to its repository by that ID
only, so a rename keeps a repository's entries and a repository that takes a
former name gets none of them.

Entries written by older builds have no ID. On startup, before serving, a
one-time pass gives each of them the ID of the repository that has its name,
when that repository was created at or before the entry; the others keep no
ID and match no repository. The pass rewrites entries in batches of 1,000,
skips those that already have an ID, resumes after interruption and writes
`meta/journal-ids` last to mark itself complete. Renames are refused until both
`meta/journal-ids` and `meta/secrets-by-id` exist. There is no schema bump; a
build without the ID ignores it.

## Schema 12: dependency batches

Bernard records under `dpend/<scope>` now store application state in `batches`:
base batch key `""`, followed by independent major batches. Updates can carry a
`new_name` for Go module path-major changes. The deprecated per-repository
updates, state, error, run and merge-request fields are cleared by the upgrade;
normal reads and writes use only batches.

The upgrade moves each legacy record into one base batch, preserving updates,
run snapshots and merge-request versions. Applying records become Failed with
"interrupted by an upgrade: open the merge request again". Upgrades from before
schema 11 also perform its error shortening and old job-id cleanup in the same
pass. Each record is written at most once, atomically with the schema bump;
re-running the migration leaves existing batches unchanged. Older builds refuse
schema 12. Back up the stopped server's data before upgrading; rollback requires
restoring that backup.

Schema 12 also adds `DepBatch.mr_updates` (9): the updates a merge request
holds, with the current versions they update from. A batch whose merge request
was opened before the field existed has none, and its outdated check compares
versions only.

Schema 12 also adds these CI fields, with no data rewrite:

- `CIRunner.kinds` (10): the job kinds the runner polls for, recorded when they
  change. Empty means workflow jobs only.
- `CIDepsJob.details` (3): one entry per update with its ref, `new_name`, npm
  range, package manager and root. `node_version` (4) and `requires` (5) hold
  the Node.js version and the runner kinds the job needs.
- `CIDepsJob.updates` (1) is deprecated: new jobs leave it empty, and it is
  decoded only for jobs queued before schema 12, which have no `details`.
