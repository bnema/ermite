// SPDX-License-Identifier: AGPL-3.0-or-later

package gitcli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"bnema.dev/zerowrap"
	"golang.org/x/sys/unix"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

var _ ports.GitRepos = (*Git)(nil)

const gitSuffix = ".git"

func (g *Git) reposDir() string   { return filepath.Join(g.dataDir, "repos") }
func (g *Git) stagingDir() string { return filepath.Join(g.reposDir(), ".staging") }
func (g *Git) trashDir() string   { return filepath.Join(g.dataDir, "trash") }

// Stage runs `git init --bare` in a new directory under repos/.staging/ and
// sets the repository defaults. The initial branch is main.
func (g *Git) Stage(ctx context.Context) (ports.StagedID, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("random staging name: %w", err)
	}
	id := ports.StagedID(hex.EncodeToString(raw[:]))
	dir := filepath.Join(g.stagingDir(), string(id))

	_, err := g.run(ctx, "init", "--quiet", "--bare", "--object-format=sha1", "--ref-format=files", "--initial-branch=main", dir)
	if err == nil {
		// changedPathsVersion=2: the Bloom filters of the commit-graph hash
		// like v2, which has no signed/unsigned char ambiguity (readers on
		// other platforms agree with the writer).
		for _, kv := range [][2]string{{"repack.writeBitmaps", "true"}, {"core.commitGraph", "true"}, {"commitGraph.changedPathsVersion", "2"}} {
			if _, err = g.run(ctx, "-C", dir, "config", "--local", kv[0], kv[1]); err != nil {
				break
			}
		}
	}
	if err != nil {
		if rerr := os.RemoveAll(dir); rerr != nil {
			log := zerowrap.FromCtx(ctx)
			log.Error().Err(rerr).Str("dir", dir).Msg("remove failed staging directory")
		}
		return "", fmt.Errorf("stage repository: %w", err)
	}
	log := zerowrap.FromCtx(ctx)
	log.Debug().Str("staged", string(id)).Msg("repository staged")
	return id, nil
}

// Publish renames the staged repository to the directory of repo,
// repos/@<id>.git (RepoDir), without replacing anything.
func (g *Git) Publish(ctx context.Context, id ports.StagedID, repo domain.RepoID) error {
	src, err := g.stagedPath(id)
	if err != nil {
		return err
	}
	dst, err := g.pathOf(repo)
	if err != nil {
		return fmt.Errorf("publish repository: %w", err)
	}
	if err := renameNoReplace(src, dst); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return domain.ErrAlreadyExists
		}
		return fmt.Errorf("publish repository %s: %w", repo, err)
	}
	log := zerowrap.FromCtx(ctx)
	// The rename succeeded: the repository exists under its final name. A
	// failed sync only weakens crash durability; returning an error here
	// would make the caller roll back the metadata of a published directory.
	if err := syncDir(g.reposDir()); err != nil {
		log.Warn().Err(err).Str("repo_id", string(repo)).Msg("sync repositories directory after publish")
	}
	log.Debug().Str("repo_id", string(repo)).Str("dir", filepath.Base(dst)).Msg("repository published")
	return nil
}

// Discard removes a staged repository.
func (g *Git) Discard(_ context.Context, id ports.StagedID) error {
	dir, err := g.stagedPath(id)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("discard staged repository %s: %w", id, err)
	}
	return nil
}

// PurgeStaging removes everything under repos/.staging/.
//
//hexcheck:ignore suspicious-business-logic-in-adapter removes staging leftovers from disk, tolerates a missing directory, and logs each removal
func (g *Git) PurgeStaging(ctx context.Context) error {
	entries, err := os.ReadDir(g.stagingDir())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read staging directory: %w", err)
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(g.stagingDir(), e.Name())); err != nil {
			return fmt.Errorf("remove staging leftover %s: %w", e.Name(), err)
		}
		log := zerowrap.FromCtx(ctx)
		log.Info().Str("entry", e.Name()).Msg("removed staging leftover")
	}
	return nil
}

// List returns the IDs of the repository directories, repos/@<id>.git.
// Every other entry is reported as invalid; .staging is not an entry.
func (g *Git) List(_ context.Context) (ports.RepoDirs, error) {
	entries, err := os.ReadDir(g.reposDir())
	if err != nil {
		return ports.RepoDirs{}, fmt.Errorf("read repositories directory: %w", err)
	}
	var out ports.RepoDirs
	for _, e := range entries {
		if e.Name() == ".staging" {
			continue
		}
		id, ok := dirID(e.Name())
		if !ok || !e.IsDir() {
			out.Invalid = append(out.Invalid, e.Name())
			continue
		}
		out.IDs = append(out.IDs, id)
	}
	return out, nil
}

// Trash moves the directory of repo, repos/@<id>.git, to
// trash/@<id>-<unix>.git.
func (g *Git) Trash(ctx context.Context, repo domain.RepoID) error {
	src, err := g.pathOf(repo)
	if err != nil {
		return fmt.Errorf("trash repository: %w", err)
	}
	if _, err := os.Lstat(src); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return domain.ErrNotFound
		}
		return fmt.Errorf("trash repository %s: %w", repo, err)
	}
	base := repo.Scope()
	stamp := time.Now().Unix()
	for i := range 100 {
		dst := filepath.Join(g.trashDir(), fmt.Sprintf("%s-%d%s", base, stamp+int64(i), gitSuffix))
		err := renameNoReplace(src, dst)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("trash repository %s: %w", repo, err)
		}
		// A cat-file process of the old directory must not serve a repository
		// created later under the same name. This runs after the rename, not
		// before: a rename that fails leaves the repository where it was, with
		// its process still serving it, and a process dropped first would only
		// be started again by the next read. Reads between the rename and the
		// forget find no directory (repoDir fails first), and the pool is keyed
		// by directory, so the stale process cannot answer for a new repository
		// before it is dropped here.
		g.cat.forget(src)
		if fn := g.onTrash.Load(); fn != nil {
			(*fn)(repo)
		}
		if err := syncDir(g.reposDir()); err != nil {
			return fmt.Errorf("trash repository %s: %w", repo, err)
		}
		log := zerowrap.FromCtx(ctx)
		log.Info().Str("repo_id", string(repo)).Str("trash", filepath.Base(dst)).Msg("repository moved to trash")
		return nil
	}
	return fmt.Errorf("trash repository %s: no free name in trash", repo)
}

// MoveNamedDir moves repos/<name>.git, the directory of a repository before
// they were named by ID, to repos/@<id>.git (RepoDir) and syncs repos/. Each
// call is safe to run again: a directory already moved is skipped. When both
// exist it moves nothing and returns an error naming both. A <name>.git that
// is not a directory (a file, a symlink) is left in place and returned as an
// error naming it, for the operator to fix by hand: the repository would
// otherwise be left without a directory.
func (g *Git) MoveNamedDir(ctx context.Context, name domain.RepoName, repo domain.RepoID) (bool, error) {
	if name.IsZero() {
		return false, fmt.Errorf("move repository directory of %s: empty name", repo)
	}
	dst, err := RepoDir(g.dataDir, repo)
	if err != nil {
		return false, fmt.Errorf("move repository directory of %s: %w", name, err)
	}
	src := filepath.Join(g.reposDir(), name.String()+gitSuffix)
	srcInfo, srcErr := os.Lstat(src)
	if srcErr != nil && !errors.Is(srcErr, fs.ErrNotExist) {
		return false, fmt.Errorf("move repository directory %s: %w", src, srcErr)
	}
	if srcErr == nil && !srcInfo.IsDir() {
		return false, fmt.Errorf("move repository directory of %s: %s is %s, not a directory; replace it by hand with the bare repository, or remove it", name, src, entryKind(srcInfo.Mode()))
	}
	_, dstErr := os.Lstat(dst)
	if dstErr != nil && !errors.Is(dstErr, fs.ErrNotExist) {
		return false, fmt.Errorf("move repository directory to %s: %w", dst, dstErr)
	}
	switch {
	case srcErr != nil:
		return false, nil // moved already, or missing: Reconcile reports it
	case dstErr == nil:
		return false, fmt.Errorf("move repository directory of %s: both %s and %s exist; keep one by hand", name, src, dst)
	}
	if err := renameNoReplace(src, dst); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, fmt.Errorf("move repository directory of %s: both %s and %s exist; keep one by hand", name, src, dst)
		}
		return false, fmt.Errorf("move repository directory of %s: %w", name, err)
	}
	if err := syncDir(g.reposDir()); err != nil {
		return true, fmt.Errorf("move repository directory of %s: sync %s: %w", name, g.reposDir(), err)
	}
	log := zerowrap.FromCtx(ctx)
	log.Debug().Str("repo", name.String()).Str("repo_id", string(repo)).Str("from", filepath.Base(src)).Str("to", filepath.Base(dst)).Msg("repository directory renamed")
	return true, nil
}

// entryKind names the type of a directory entry that is not a directory, for
// a message to the operator.
func entryKind(m fs.FileMode) string {
	switch {
	case m.IsRegular():
		return "a file"
	case m&fs.ModeSymlink != 0:
		return "a symlink"
	case m&fs.ModeNamedPipe != 0:
		return "a named pipe"
	case m&fs.ModeSocket != 0:
		return "a socket"
	case m&fs.ModeDevice != 0:
		return "a device"
	}
	return "an entry of mode " + m.Type().String()
}

// stagedPath returns the directory of a staged repository, rejecting
// identifiers that are not the hex names Stage produces.
func (g *Git) stagedPath(id ports.StagedID) (string, error) {
	if _, err := hex.DecodeString(string(id)); err != nil || len(id) != 32 {
		return "", fmt.Errorf("invalid staged repository id %q", id)
	}
	return filepath.Join(g.stagingDir(), string(id)), nil
}

// renameNoReplace renames src to dst and fails with fs.ErrExist if dst
// exists, even as an empty directory. Filesystems without RENAME_NOREPLACE
// fall back to a check before the rename.
func renameNoReplace(src, dst string) error {
	err := unix.Renameat2(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, unix.EEXIST):
		return fs.ErrExist
	case errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOSYS), errors.Is(err, unix.ENOTSUP):
		if _, serr := os.Lstat(dst); serr == nil {
			return fs.ErrExist
		}
		return os.Rename(src, dst)
	}
	return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
}

// syncDir flushes a directory so a rename in it survives a crash.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Sync()
}

// RepoDir returns the directory of the repository of ID id,
// repos/@<id>.git below the data directory (domain.RepoID.Scope): the one
// place that names a repository directory. It does not check that it exists.
// An ID that domain.ParseRepoID refuses gives no path but an error matching
// domain.ErrInvalid.
func RepoDir(dataDir string, id domain.RepoID) (string, error) {
	if _, err := domain.ParseRepoID(string(id)); err != nil {
		return "", err
	}
	return filepath.Join(dataDir, "repos", id.Scope()+gitSuffix), nil
}

// dirID returns the ID of the repository directory entry, "@<id>.git".
func dirID(entry string) (domain.RepoID, bool) {
	scope, ok := strings.CutSuffix(entry, gitSuffix)
	if !ok {
		return "", false
	}
	raw, ok := strings.CutPrefix(scope, domain.RepoScopeMarker)
	if !ok {
		return "", false
	}
	id, err := domain.ParseRepoID(raw)
	return id, err == nil
}

// OnTrash registers fn, which Trash calls with the ID of the repository after
// it moved its directory away. Another reader of the repository (the
// ermitegit adapter) uses it to drop what it holds open. Call it once while
// wiring, before the adapter serves.
func (g *Git) OnTrash(fn func(id domain.RepoID)) { g.onTrash.Store(&fn) }

// pathOf returns the directory of repo (RepoDir), whether or not it exists.
// An invalid ID names no repository: it is domain.ErrNotFound, whose text
// leaves the ID out (it reaches the user).
func (g *Git) pathOf(repo domain.RepoID) (string, error) {
	dir, err := RepoDir(g.dataDir, repo)
	if err != nil {
		return "", fmt.Errorf("%w: invalid repository ID", domain.ErrNotFound)
	}
	return dir, nil
}

// repoDir returns the directory of repo, or domain.ErrNotFound if the ID is
// invalid or the directory is missing.
func (g *Git) repoDir(repo domain.RepoID) (string, error) {
	dir, err := g.pathOf(repo)
	if err != nil {
		return "", err
	}
	return existingDir(dir, string(repo))
}

// existingDir returns dir if it is a directory, domain.ErrNotFound if it is
// missing or something else. label names the repository in errors.
func existingDir(dir, label string) (string, error) {
	fi, err := os.Stat(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", domain.ErrNotFound
		}
		return "", fmt.Errorf("repository %q: %w", label, err)
	}
	if !fi.IsDir() {
		return "", domain.ErrNotFound
	}
	return dir, nil
}

// DefaultBranch reads HEAD and checks the branch with `git for-each-ref`.
func (g *Git) DefaultBranch(ctx context.Context, repo domain.RepoID) (string, bool, error) {
	dir, err := g.repoDir(repo)
	if err != nil {
		return "", false, err
	}
	ref, err := readHead(dir)
	if err != nil {
		return "", false, fmt.Errorf("read HEAD: %w", err)
	}
	branch, ok := strings.CutPrefix(ref, headsRefPrefix)
	if !ok {
		return "", false, fmt.Errorf("HEAD of %s points outside refs/heads: %q", repo, ref)
	}
	out, err := g.run(ctx, "-C", dir, "for-each-ref", "--count=1", "--format=%(refname)", ref)
	if err != nil {
		return "", false, fmt.Errorf("look up %s: %w", ref, err)
	}
	return branch, strings.TrimSpace(out) == ref, nil
}

// HasBranch checks refs/heads/<branch> with `git for-each-ref` after
// `git check-ref-format`, which rejects the glob characters for-each-ref
// would otherwise interpret.
func (g *Git) HasBranch(ctx context.Context, repo domain.RepoID, branch string) (bool, error) {
	dir, err := g.repoDir(repo)
	if err != nil {
		return false, err
	}
	ref := headsRefPrefix + branch
	if branch == "" || strings.HasPrefix(branch, "-") {
		return false, nil
	}
	if _, err := g.run(ctx, "check-ref-format", ref); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return false, nil
		}
		return false, err
	}
	out, err := g.run(ctx, "-C", dir, "for-each-ref", "--format=%(refname)", ref)
	if err != nil {
		return false, fmt.Errorf("look up %s: %w", ref, err)
	}
	return strings.TrimSpace(out) == ref, nil
}

// HeadBranch reads the HEAD file of the bare repository (files ref backend).
// It is empty when HEAD is detached.
func (g *Git) HeadBranch(ctx context.Context, repo domain.RepoID) (string, error) {
	dir, err := g.repoDir(repo)
	if err != nil {
		return "", err
	}
	ref, err := readHead(dir)
	if err != nil {
		return "", fmt.Errorf("read HEAD: %w", err)
	}
	return strings.TrimPrefix(ref, headsRefPrefix), nil
}

// SetDefaultBranch runs `git symbolic-ref HEAD refs/heads/<branch>`.
func (g *Git) SetDefaultBranch(ctx context.Context, repo domain.RepoID, branch string) error {
	dir, err := g.repoDir(repo)
	if err != nil {
		return err
	}
	if branch == "" || strings.HasPrefix(branch, "-") {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	if _, err := g.run(ctx, "check-ref-format", "--branch", branch); err != nil {
		return fmt.Errorf("invalid branch name %q: %w", branch, err)
	}
	if _, err := g.run(ctx, "-C", dir, "symbolic-ref", "HEAD", headsRefPrefix+branch); err != nil {
		return fmt.Errorf("set HEAD: %w", err)
	}
	return nil
}

// Maintain runs `git commit-graph write --reachable --changed-paths --split`.
func (g *Git) Maintain(ctx context.Context, repo domain.RepoID) error {
	dir, err := g.repoDir(repo)
	if err != nil {
		return err
	}
	if _, err := g.run(ctx, "-C", dir, "commit-graph", "write", "--reachable", "--changed-paths", "--split"); err != nil {
		return fmt.Errorf("maintain %s: %w", repo, err)
	}
	return nil
}
