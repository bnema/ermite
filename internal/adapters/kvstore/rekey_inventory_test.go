// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rekeyPending are the repoDataFamilies prefixes still named by the repository
// name. Each later task of the re-key moves a family from here to
// rekeyFamilies; the last one deletes this list (see rekeyRepos).
var rekeyPending = []string{
	// CI
	runPrefix, checkPrefix, runNumPrefix, concurPrefix, concurMarkPrefixAll, implicitConcurPrefix, implicitMarkPrefix,
	refTipPrefix, workflowOffPrefix, repoTokenRepoPrefix, artifactPrefix, artifactUsePrefix,
	// CI settings
	secretPrefix + "r/", variablePrefix + "r/", secretPrefix + "e/", variablePrefix + "e/", envPrefix,
	// releases
	"rel/", "reltag/", "relassets/", "reluse/", "rellatest/",
	// mirror, dependencies, languages, traffic
	mirrorRepoPrefix, mirrorStatePrefix, mirrorSnapshotPrefix, depsPendPrefix, depsIgnPrefix, languagesPrefix,
	trafficUniquePrefix, trafficAggPrefix,
}

// rekeyByGlobalID are the prefixes of the keys that Delete removes with the
// repository but that are named by a global ID (run, job, token, artifact,
// release), never by the repository: they stay as they are.
var rekeyByGlobalID = []string{
	runSrcPrefix, openPrefix, jobPrefix, jobCtxPrefix, readyPrefix, activePrefix, jobTokPrefix, annotPrefix,
	repoTokenPrefix, repoTokenHashPrefix, repoTokenJobPrefix, resolutionPrefix,
	artifactIDPrefix, artifactBlkPrefix, "relid/", "relasset/",
}

// rekeyOwner names the set that owns a prefix: a registered family, pending,
// or global.
type rekeyOwner struct{ set, family string }

// rekeyOwners maps every prefix of the three sets to its owner. A prefix owned
// twice, or owned by a set and also a prefix of another one of the sets, is
// reported through dup.
func rekeyOwners(dup func(prefix string, a, b rekeyOwner)) map[string]rekeyOwner {
	owners := map[string]rekeyOwner{}
	add := func(p string, o rekeyOwner) {
		for q, other := range owners {
			if q == p || strings.HasPrefix(q, p) || strings.HasPrefix(p, q) {
				dup(p, other, o)
			}
		}
		owners[p] = o
	}
	for _, f := range rekeyFamilies {
		for _, p := range f.prefixes {
			add(p, rekeyOwner{"registered", f.name})
		}
	}
	for _, p := range rekeyPending {
		add(p, rekeyOwner{set: "pending"})
	}
	for _, p := range rekeyByGlobalID {
		add(p, rekeyOwner{set: "global"})
	}
	return owners
}

// Every prefix that Delete's inventory declares, its global dependents and its
// scans included, has exactly one owner, and every owned prefix is declared,
// whatever data a store holds.
func TestRekeyOwnsEveryDeclaredPrefix(t *testing.T) {
	owners := rekeyOwners(func(p string, a, b rekeyOwner) {
		t.Errorf("prefix %q is owned twice: %v and %v", p, a, b)
	})
	declared := map[string]string{} // prefix → the set it must be in
	declare := func(p, kind string) {
		switch prev, ok := declared[p]; {
		case !ok:
			declared[p] = kind
		case prev != kind:
			t.Errorf("prefix %q is declared both %s and %s", p, prev, kind)
		case kind == "named":
			t.Errorf("repoDataFamilies declares prefix %q twice", p)
		}
		// The same global prefix may serve several families.
	}
	for _, f := range repoDataFamilies {
		declare(f.prefix, "named")
		for _, g := range f.globals {
			declare(g, "global")
		}
	}
	for _, sc := range repoDataScans {
		declare(sc.prefix, "global")
	}
	for p, kind := range declared {
		o, ok := owners[p]
		if !ok {
			t.Errorf("declared prefix %q is in no rekey family, nor in rekeyPending or rekeyByGlobalID", p)
			continue
		}
		if kind == "global" && o.set != "global" {
			t.Errorf("prefix %q is named by a global ID but owned by %v", p, o)
		}
		if kind == "named" && o.set == "global" {
			t.Errorf("prefix %q is named by the repository but listed in rekeyByGlobalID", p)
		}
	}
	for p := range owners {
		assert.Contains(t, declared, p, "owned prefix %q is not in repoDataFamilies or repoDataScans", p)
	}
}

func TestRekeyOwnersReportDuplicates(t *testing.T) {
	restore := rekeyFamilies
	t.Cleanup(func() { rekeyFamilies = restore })
	rekeyFamilies = append(slices.Clone(restore), prefixFamily("run", runPrefix))
	var dups []string
	rekeyOwners(func(p string, _, _ rekeyOwner) { dups = append(dups, p) })
	assert.Equal(t, []string{runPrefix}, dups, "a registered prefix still pending is owned twice")
}

// rekeyProbe names the repository of the inventory test: no prefix or global
// ID contains it, so a key holding it is a key named by the repository.
const rekeyProbe = "rekeyprobe"

// The populated store: every key the Delete inventory finds for a repository
// matches its owner, every owner is exercised, and every key of the store that
// names the repository, by name or by scope, is in the inventory. The writers
// put the keys of a registered family under the scope already.
func TestRekeyCoversTheDeleteInventory(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	repo := mustRepoName(t, rekeyProbe)
	fillEveryFamily(t, s, repo)
	snap := s.db.Snapshot(ctx)
	sc, _, err := repoScopeOf(ctx, snap, repo)
	require.NoError(t, err)

	hitFamily := map[string]bool{}
	hitPrefix := map[string]bool{}
	inInventory := map[string]bool{}
	inventory, err := repoDataKeys(ctx, snap, repo)
	require.NoError(t, err)
	for _, raw := range inventory {
		k := string(raw)
		if _, ok := snap.Get(ctx, raw); !ok {
			continue // listed for deletion but absent: nothing to move
		}
		inInventory[k] = true
		var owners []string
		for _, f := range rekeyFamilies {
			if _, ok := segmentPrefix(k, f.prefixes, string(sc)); ok {
				hitFamily[f.name] = true
				owners = append(owners, "registered "+f.name)
			}
		}
		if p, ok := namedPrefix(k, rekeyPending); ok {
			hitPrefix[p] = true
			owners = append(owners, "pending "+p)
		}
		if p, ok := globalPrefix(k, rekeyByGlobalID); ok {
			assert.NotContains(t, k, rekeyProbe, "a key under a global ID prefix names the repository")
			hitPrefix[p] = true
			owners = append(owners, "global "+p)
		}
		switch len(owners) {
		case 0:
			t.Errorf("key %q of the Delete inventory is in no rekey family, nor in rekeyPending or rekeyByGlobalID", k)
		case 1:
		default:
			t.Errorf("key %q is owned more than once: %v", k, owners)
		}
	}
	for _, f := range rekeyFamilies {
		assert.True(t, hitFamily[f.name], "registered family %q has no record: extend fillEveryFamily", f.name)
	}
	for _, p := range slices.Concat(rekeyPending, rekeyByGlobalID) {
		assert.True(t, hitPrefix[p], "prefix %q has no record: extend fillEveryFamily", p)
	}
	for k := range snap.Prefix(ctx, nil) {
		ks := string(k)
		names := strings.Contains(ks, rekeyProbe) || strings.Contains(ks, string(sc))
		if !names || ks == string(repoKey(repo)) || strings.HasPrefix(ks, journalPrefix) {
			continue
		}
		assert.True(t, inInventory[ks], "key %q names the repository but Delete does not list it", ks)
	}
}

// namedPrefix returns the prefix of prefixes that names the key by repository:
// <prefix><name> or <prefix><name>/....
func namedPrefix(key string, prefixes []string) (string, bool) {
	return segmentPrefix(key, prefixes, rekeyProbe)
}

// segmentPrefix returns the prefix of prefixes under which the key is
// <prefix><seg> or <prefix><seg>/....
func segmentPrefix(key string, prefixes []string, seg string) (string, bool) {
	for _, p := range prefixes {
		rest, ok := strings.CutPrefix(key, p+seg)
		if ok && (rest == "" || rest[0] == '/') {
			return p, true
		}
	}
	return "", false
}

func globalPrefix(key string, prefixes []string) (string, bool) {
	for _, p := range prefixes {
		if strings.HasPrefix(key, p) {
			return p, true
		}
	}
	return "", false
}

// A family of Delete's inventory is listed by scope exactly when the re-key
// moves it: Delete looks for the keys where the writers put them.
func TestDeleteListsRegisteredFamiliesByScope(t *testing.T) {
	registered := map[string]bool{}
	for _, f := range rekeyFamilies {
		for _, p := range f.prefixes {
			registered[p] = true
		}
	}
	for _, f := range repoDataFamilies {
		assert.Equal(t, registered[f.prefix], f.byScope, "prefix %q: byScope must match rekeyFamilies", f.prefix)
	}
}
