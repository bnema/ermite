// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

func TestGeneratedReportExcludesPathsAndReservedFiles(t *testing.T) {
	for _, file := range []string{"", "/etc/file", "../file", "out/../file", "./file", "out//file", "file/", ".git/config", ".github/workflows/test.yml", "sub/.git/config", "sub/.github/file", "outside.txt", "out/go.mod", "out/go.sum", "out/package.json", "out/package-lock.json", "out/npm-shrinkwrap.json", "out/pnpm-lock.yaml", "out/yarn.lock", "out/bun.lock", "out/bun.lockb"} {
		t.Run(file, func(t *testing.T) {
			rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
			rr.rec.Generate = &domain.DependencyGenerate{Command: "make generate", Paths: []string{"out/**", ".git/**", ".github/**", "sub/**"}}
			rr.open(goUpdate())
			run, job := rr.endedRun(domain.CISuccess)
			report := ports.DepsReport{Files: []ports.DepsFile{{Path: file}}}
			require.ErrorIs(t, rr.b.CheckDepsReport(t.Context(), run, job, report), domain.ErrInvalid)
		})
	}
}

func TestGeneratedReportRejectsNonRegularTargetsAndParents(t *testing.T) {
	for _, c := range []struct {
		file string
		kind domain.EntryKind
	}{
		{"out", domain.EntrySymlink}, {"out", domain.EntrySubmodule}, {"out", domain.EntryDirectory},
		{"out/file", domain.EntrySymlink}, {"out/file", domain.EntrySubmodule}, {"out/file", domain.EntryFile},
	} {
		t.Run(c.file+":"+string(c.kind), func(t *testing.T) {
			rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
			rr.rec.Generate = &domain.DependencyGenerate{Command: "make generate", Paths: []string{"**"}}
			rr.open(goUpdate())
			rr.reader.EXPECT().GetTree(t.Context(), testRepoID(rr.repo.String()), domain.RevisionOf(oid("a")), domain.TreePath{}, false).
				Return(domain.Tree{Entries: []domain.TreeEntry{{Name: "out", Kind: c.kind}}}, nil).Once()
			run, job := rr.endedRun(domain.CISuccess)
			report := ports.DepsReport{Files: []ports.DepsFile{{Path: c.file}}}
			require.ErrorContains(t, rr.b.CheckDepsReport(t.Context(), run, job, report), "not a regular file or has a non-directory parent")
		})
	}
}

func TestGeneratedReportPublishesSnapshotFilesWithMajorUpdate(t *testing.T) {
	rr := newRunnerRig(t, "module example.com/app\ngo 1.24\nrequire example.com/lib v1.0.0\n")
	rr.files["main.go"] = "package main\nimport _ \"example.com/lib/sub\"\nvar X = 1\n"
	rr.rec.Generate = &domain.DependencyGenerate{Command: "make generate", Paths: []string{"main.go", "**/*_templ.go", "go.mod", "go.sum"}}
	rr.open(domain.DepUpdate{DepRef: domain.DepRef{Ecosystem: domain.EcosystemGoMod, Name: "example.com/lib", Version: "v2.0.0"}, Current: "v1.0.0", NewName: "example.com/lib/v2"})
	rr.rec.Generate = &domain.DependencyGenerate{Command: "other", Paths: []string{"outside.txt"}}
	rr.reader.EXPECT().GetTree(mock.Anything, testRepoID(rr.repo.String()), domain.RevisionOf(oid("a")), domain.TreePath{}, false).
		Return(domain.Tree{Entries: []domain.TreeEntry{{Name: "go.mod", Kind: domain.EntryFile}, {Name: "go.sum", Kind: domain.EntryFile}, {Name: "main.go", Kind: domain.EntryExecutable}}}, nil)
	mod := "module example.com/app\ngo 1.24\nrequire example.com/lib/v2 v2.0.0\n"
	main := "package main\nimport _ \"example.com/lib/v2/sub\"\nvar X = 2\n"
	generated := "package main\nvar generated = true\n"
	run, job := rr.endedRun(domain.CISuccess)
	require.ErrorIs(t, rr.b.CheckDepsReport(t.Context(), run, job, ports.DepsReport{Files: []ports.DepsFile{{Path: "outside.txt"}}}), domain.ErrInvalid)
	for _, file := range []string{"go.mod", "go.sum"} {
		report := ports.DepsReport{Files: []ports.DepsFile{{Path: file, Content: []byte("not a Go manifest")}}}
		require.ErrorContains(t, rr.b.CheckDepsReport(t.Context(), run, job, report), "check the gomod updates")
	}
	report := &ports.DepsReport{Files: []ports.DepsFile{{Path: "go.mod", Content: []byte(mod)}, {Path: "main.go", Content: []byte(main)}, {Path: "x_templ.go", Content: []byte(generated)}}}
	require.NoError(t, rr.b.CheckDepsReport(t.Context(), run, job, *report))
	rr.end(report, domain.CISuccess)
	require.Equal(t, domain.DepsIdle, rr.rec.Base().State)
	require.EqualValues(t, 7, rr.rec.Base().MR)
	require.False(t, rr.mr(7).IsDraft())
	require.Len(t, rr.trees, 2)
	require.Equal(t, map[domain.TreePath][]byte{mustPath(t, "go.mod"): []byte(mod), mustPath(t, "main.go"): []byte(main), mustPath(t, "x_templ.go"): []byte(generated)}, rr.trees[1])
}

func TestRunnerReportAlwaysExcludesGitMetadata(t *testing.T) {
	for _, generated := range []bool{false, true} {
		rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
		if generated {
			rr.rec.Generate = &domain.DependencyGenerate{Command: "make generate", Paths: []string{"**"}}
		}
		rr.open(goUpdate())
		run, job := rr.endedRun(domain.CISuccess)
		for _, file := range []string{".gitmodules", ".gitattributes", "out/.GitModules", "out/deep/.GITATTRIBUTES", "out/.gitmodules/file", "out/.gitattributes/file"} {
			report := ports.DepsReport{Files: []ports.DepsFile{{Path: file}}}
			require.ErrorContains(t, rr.b.CheckDepsReport(t.Context(), run, job, report), "invalid report path")
		}
	}
}

func TestGeneratedReportRejectsFileDirectoryConflict(t *testing.T) {
	for _, paths := range [][]string{{"out", "out-note", "out/file"}, {"out/file", "out-note", "out"}} {
		t.Run(paths[0], func(t *testing.T) {
			rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
			rr.rec.Generate = &domain.DependencyGenerate{Command: "make generate", Paths: []string{"**"}}
			rr.open(goUpdate())
			run, job := rr.endedRun(domain.CISuccess)
			var report ports.DepsReport
			for _, path := range paths {
				report.Files = append(report.Files, ports.DepsFile{Path: path})
			}
			err := rr.b.CheckDepsReport(t.Context(), run, job, report)
			require.ErrorIs(t, err, domain.ErrInvalid)
			require.ErrorContains(t, err, `report path "out" is an ancestor of "out/file"`)
		})
	}
}

func TestGeneratedReportRejectsBackslashes(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.rec.Generate = &domain.DependencyGenerate{Command: "make generate", Paths: []string{"**"}}
	rr.open(goUpdate())
	run, job := rr.endedRun(domain.CISuccess)
	for _, file := range []string{`.github\workflows\x.yml`, `out\..\f`} {
		report := ports.DepsReport{Files: []ports.DepsFile{{Path: file}}}
		err := rr.b.CheckDepsReport(t.Context(), run, job, report)
		require.ErrorIs(t, err, domain.ErrInvalid)
		require.ErrorContains(t, err, "invalid report path")
	}
}

func TestGeneratedReportLimits(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name                   string
		count, size, lastExtra int
		wantError              string
	}{
		{"64 files", 64, 1, 0, ""},
		{"65 files", 65, 1, 0, "the report has 65 files, at most 64"},
		{"2 MiB file", 1, 2 * mib, 0, ""},
		{"2 MiB plus one file", 1, 2 * mib, 1, `"generated-0.txt" is larger than 2097152 bytes`},
		{"8 MiB total", 8, mib, 0, ""},
		{"8 MiB plus one total", 8, mib, 1, "the report is larger than 8388608 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
			rr.rec.Generate = &domain.DependencyGenerate{Command: "make generate", Paths: []string{"generated-*.txt"}}
			rr.open(goUpdate())
			run, job := rr.endedRun(domain.CISuccess)
			// The base already has the selected Go version; the report contains only generated files.
			rr.files["go.mod"] = goModText("go 1.24", "", textNew)
			if tc.wantError == "" {
				rr.reader.EXPECT().GetTree(mock.Anything, testRepoID(rr.repo.String()), domain.RevisionOf(oid("a")), domain.TreePath{}, false).
					Return(domain.Tree{Entries: []domain.TreeEntry{{Name: "go.mod", Kind: domain.EntryFile}}}, nil).Once()
			}
			var report ports.DepsReport
			for i := range tc.count {
				n := tc.size
				if i == tc.count-1 {
					n += tc.lastExtra
				}
				report.Files = append(report.Files, ports.DepsFile{Path: fmt.Sprintf("generated-%d.txt", i), Content: make([]byte, n)})
			}
			err := rr.b.CheckDepsReport(t.Context(), run, job, report)
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, domain.ErrInvalid)
				require.ErrorContains(t, err, tc.wantError)
			}
		})
	}
}
