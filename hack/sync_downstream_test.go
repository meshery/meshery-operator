// Package hack holds tests for the release-time scripts in this directory and
// for the Makefile's tool targets. They are exercised through `go test ./...`
// (and therefore `make test` and CI) rather than a separate shell harness, so
// the build and release plumbing is covered by the same gate as the operator's
// Go code.
package hack

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fixtureVersion is the operator release the testdata chart tree currently
// advertises. The tree is a verbatim copy of meshery/meshery master's
// install/kubernetes/helm charts, so the stamp is proven against the real files
// it will meet on the next release rather than a hand-written sketch.
const fixtureVersion = "1.0.5"

// stampVersion is what the tests stamp the fixture to. Deliberately unlike any
// real release so a leftover match cannot be an accident of overlapping digits.
const stampVersion = "9.9.9"

// prereleaseVersion is stampVersion's release candidate. The semver guard admits
// prereleases, so every stamped value has to round-trip a version containing a
// '-' - which is also the character shields.io reads as a badge field separator.
const prereleaseVersion = "9.9.9-rc.1"

// badgeVersion is the version as it appears inside a shields.io badge path,
// where a '-' belonging to the value must be doubled to survive the
// label-message-colour split. Mirrors what helm-docs emits.
func badgeVersion(version string) string {
	return strings.ReplaceAll(version, "-", "--")
}

// parentChartReadme is the operator chart's own README, relative to the helm
// directory. It is the file the issue caught advertising 1.0.0 beside a 1.0.5
// Chart.yaml, so it turns up both in the contract map and among the cases that
// pin what happens when a stamp pattern stops matching.
const parentChartReadme = "meshery-operator/README.md"

// versionedChartFiles is the complete set of files under the operator chart that
// advertise the operator release, with the line each must carry afterwards.
//
// This map IS the contract the issue reported broken: the stamp used to cover
// only the first three entries, and everything below them drifted - both
// subcharts sat on `stable-latest`, and the parent README advertised 1.0.0 while
// the Chart.yaml beside it read 1.0.5. Deleting an entry here to make a change
// pass is the bug, not the fix.
func versionedChartFiles(version string) map[string][]string {
	return map[string][]string{
		"meshery-operator/Chart.yaml": {
			"version: " + version,
			`appVersion: "` + version + `"`,
		},
		"meshery-operator/values.yaml": {
			`  tag: "` + version + `"`,
		},
		parentChartReadme: {
			"![Version: " + version + "](https://img.shields.io/badge/Version-" + badgeVersion(version) + "-informational",
			"![AppVersion: " + version + "](https://img.shields.io/badge/AppVersion-" + badgeVersion(version) + "-informational",
			"| image.tag | string | `\"" + version + "\"`",
		},
		"meshery-operator/charts/meshery-broker/Chart.yaml": {
			`appVersion: "` + version + `"`,
		},
		"meshery-operator/charts/meshery-broker/README.md": {
			"![AppVersion: " + version + "](https://img.shields.io/badge/AppVersion-" + badgeVersion(version) + "-informational",
		},
		"meshery-operator/charts/meshery-meshsync/Chart.yaml": {
			`appVersion: "` + version + `"`,
		},
		"meshery-operator/charts/meshery-meshsync/README.md": {
			"![AppVersion: " + version + "](https://img.shields.io/badge/AppVersion-" + badgeVersion(version) + "-informational",
		},
	}
}

// helmDir is where the charts live inside a meshery/meshery checkout.
const helmDir = "install/kubernetes/helm"

// newCheckout materialises a throwaway copy of the fixture meshery checkout and
// returns its path.
//
// The parent chart starts out pre-vendored at the target version. That is the
// precondition the script's step-3 skip used to key on, and it is what makes
// TestSyncDownstreamReVendorsOnContentChange meaningful: the re-vendor there can
// only have been driven by the chart's content changing, never by the version.
func newCheckout(t *testing.T, version string) string {
	t.Helper()

	dir := t.TempDir()
	copyTree(t, filepath.Join("testdata", "meshery"), dir)

	parent := filepath.Join(dir, helmDir, "meshery")
	writeFile(t, filepath.Join(parent, "Chart.lock"),
		"dependencies:\n- name: meshery-operator\n  repository: \"file://../meshery-operator\"\n  version: "+version+"\n")
	writeFile(t, filepath.Join(parent, "charts", "meshery-operator-"+version+".tgz"), "pre-vendored placeholder\n")

	// The script's closing summary asks git whether anything changed. Without a
	// repository that call errors to stderr on every run; with one the test
	// exercises the same reporting branch a release does.
	run(t, dir, "git", "init", "-q")

	return dir
}

// helmCallLog is where the stub records its invocations, at the checkout root so
// it stays outside the chart tree the assertions walk.
const helmCallLog = ".helm-calls"

// writeHelmStub installs a stand-in for `helm dependency update` inside the
// checkout and returns its path.
//
// The tests stay hermetic - no helm on PATH, no network - but step 3's decision
// to re-vendor is behaviour worth asserting rather than avoiding, so the stub
// records every invocation and reproduces the two side effects the script's own
// skip condition reads back: the vendored archive and the Chart.lock entry.
func writeHelmStub(t *testing.T, checkout string) string {
	t.Helper()

	path := filepath.Join(checkout, ".helm-stub")
	writeFile(t, path, `#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$HELM_STUB_LOG"
chart="$3"
mkdir -p "$chart/charts"
printf 'packaged meshery-operator %s\n' "$HELM_STUB_VERSION" \
  > "$chart/charts/meshery-operator-$HELM_STUB_VERSION.tgz"
printf 'dependencies:\n- name: meshery-operator\n  repository: "file://../meshery-operator"\n  version: %s\n' \
  "$HELM_STUB_VERSION" > "$chart/Chart.lock"
`)
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
	return path
}

// helmCalls returns the arguments of every re-vendor the script has performed
// against this checkout, across all runs so far.
func helmCalls(t *testing.T, checkout string) []string {
	t.Helper()

	body, err := os.ReadFile(filepath.Join(checkout, helmCallLog))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("reading %s: %v", helmCallLog, err)
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

// runSync invokes hack/sync-downstream.sh against a checkout, returning its
// combined output and any failure.
func runSync(t *testing.T, checkout, version string) (string, error) {
	t.Helper()

	crds := filepath.Join(t.TempDir(), "crds.yaml")
	writeFile(t, crds, "# rendered CRD bundle placeholder\n")

	script, err := filepath.Abs("sync-downstream.sh")
	if err != nil {
		t.Fatalf("resolving script path: %v", err)
	}
	cmd := exec.Command("bash", script, checkout, version)
	cmd.Env = append(os.Environ(),
		"CRDS_SRC="+crds,
		"HELM_BIN="+writeHelmStub(t, checkout),
		"HELM_STUB_LOG="+filepath.Join(checkout, helmCallLog),
		"HELM_STUB_VERSION="+version,
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestSyncDownstreamStampsEveryVersionedFile is the regression test for
// meshery/meshery-operator#878. It fails against the previous partial-coverage
// stamp, which left both subcharts and every README untouched.
func TestSyncDownstreamStampsEveryVersionedFile(t *testing.T) {
	checkout := newCheckout(t, stampVersion)

	out, err := runSync(t, checkout, stampVersion)
	if err != nil {
		t.Fatalf("sync-downstream.sh failed: %v\n%s", err, out)
	}

	assertStampedTo(t, checkout, stampVersion)
	assertNoFileAdvertises(t, checkout, fixtureVersion)
}

// assertStampedTo checks every value in the contract map, plus the parent
// meshery chart's dependency on the operator.
func assertStampedTo(t *testing.T, checkout, version string) {
	t.Helper()

	for rel, wantLines := range versionedChartFiles(version) {
		body := readFile(t, filepath.Join(checkout, helmDir, rel))
		for _, want := range wantLines {
			if !strings.Contains(body, want) {
				t.Errorf("%s: not stamped to %s - missing %q", rel, version, want)
			}
		}
	}

	parent := readFile(t, filepath.Join(checkout, helmDir, "meshery", "Chart.yaml"))
	if !strings.Contains(parent, "- name: meshery-operator\n    version: "+version) {
		t.Errorf("meshery/Chart.yaml: meshery-operator dependency not bumped to %s", version)
	}
}

// assertNoFileAdvertises sweeps the whole chart tree for a version that should
// no longer appear anywhere in it. A per-file assertion cannot catch a versioned
// line nobody thought to list; this can, and it is what would have caught the
// subchart drift years ago.
//
// The fixture is trimmed by a rule independent of what the stamp touches (every
// non-template file under the operator chart), so this sweep can surface a drift
// site nobody has thought of yet rather than only re-confirm the known ones.
func assertNoFileAdvertises(t *testing.T, checkout, version string) {
	t.Helper()

	for _, rel := range walkFiles(t, filepath.Join(checkout, helmDir)) {
		if strings.HasSuffix(rel, ".tgz") {
			continue // opaque archive; step 3 of the script owns it
		}
		body := readFile(t, filepath.Join(checkout, helmDir, rel))
		for i, line := range strings.Split(body, "\n") {
			if strings.Contains(line, version) {
				t.Errorf("%s:%d still advertises %s: %s",
					rel, i+1, version, strings.TrimSpace(line))
			}
		}
	}
}

// TestSyncDownstreamLeavesSubchartOwnVersionAlone pins the other half of the
// contract: a subchart's `version` tracks the subchart's own lifecycle, not the
// operator release, and the stamp must not touch it. The two live one line apart
// in the same file, so a careless `^version:` rewrite would take both.
func TestSyncDownstreamLeavesSubchartOwnVersionAlone(t *testing.T) {
	checkout := newCheckout(t, stampVersion)

	if out, err := runSync(t, checkout, stampVersion); err != nil {
		t.Fatalf("sync-downstream.sh failed: %v\n%s", err, out)
	}

	for _, subchart := range []string{"meshery-broker", "meshery-meshsync"} {
		base := filepath.Join(checkout, helmDir, "meshery-operator", "charts", subchart)

		if got := readFile(t, filepath.Join(base, "Chart.yaml")); !strings.Contains(got, "version: 0.5.0") {
			t.Errorf("%s/Chart.yaml: subchart's own version was rewritten; it must stay 0.5.0", subchart)
		}
		if got := readFile(t, filepath.Join(base, "README.md")); !strings.Contains(got, "![Version: 0.5.0]") {
			t.Errorf("%s/README.md: subchart's own Version badge was rewritten; it must stay 0.5.0", subchart)
		}
	}
}

// TestSyncDownstreamIsIdempotent pins the property the script's header claims:
// a second run at the same version produces no further changes. The release
// workflow commits whatever the script leaves behind, so a non-idempotent stamp
// would churn meshery/meshery on every re-run.
//
// Run over a prerelease as well as a plain release: '-' is the shields.io badge
// field separator, so a badge rewrite that stops at the first one appended the
// prerelease suffix again on every pass while every plain-version case stayed
// clean.
func TestSyncDownstreamIsIdempotent(t *testing.T) {
	for _, version := range []string{stampVersion, prereleaseVersion} {
		t.Run(version, func(t *testing.T) {
			checkout := newCheckout(t, version)

			if out, err := runSync(t, checkout, version); err != nil {
				t.Fatalf("first run failed: %v\n%s", err, out)
			}
			first := snapshot(t, filepath.Join(checkout, helmDir))

			if out, err := runSync(t, checkout, version); err != nil {
				t.Fatalf("second run failed: %v\n%s", err, out)
			}
			second := snapshot(t, filepath.Join(checkout, helmDir))

			for rel, want := range first {
				if got, ok := second[rel]; !ok {
					t.Errorf("%s: removed by the second run", rel)
				} else if got != want {
					t.Errorf("%s: second run changed it; the stamp is not idempotent", rel)
				}
			}
			for rel := range second {
				if _, ok := first[rel]; !ok {
					t.Errorf("%s: created by the second run", rel)
				}
			}
		})
	}
}

// TestSyncDownstreamStampsAPrereleaseThenTheFinalRelease walks the sequence a
// release candidate actually takes: stamp the prerelease, then stamp the final
// release over the same tree. Both halves have to be exact - a badge rewrite
// that consumes only up to the first '-' leaves `Version-9.9.9-rc.1-rc.1-` after
// the first step and a stale `-rc.1` after the second, while the old
// prefix-only assertion accepted each of them.
func TestSyncDownstreamStampsAPrereleaseThenTheFinalRelease(t *testing.T) {
	checkout := newCheckout(t, prereleaseVersion)

	if out, err := runSync(t, checkout, prereleaseVersion); err != nil {
		t.Fatalf("prerelease stamp failed: %v\n%s", err, out)
	}
	assertStampedTo(t, checkout, prereleaseVersion)
	assertNoFileAdvertises(t, checkout, fixtureVersion)

	// The final release goes over the top of the candidate. Nothing may keep the
	// candidate's suffix, in a badge or anywhere else.
	if out, err := runSync(t, checkout, stampVersion); err != nil {
		t.Fatalf("final release stamp failed: %v\n%s", err, out)
	}
	assertStampedTo(t, checkout, stampVersion)
	assertNoFileAdvertises(t, checkout, "rc.1")
}

// TestSyncDownstreamReVendorsOnContentChange pins step 3's trigger: the vendored
// archive folds in every file the stamp rewrites, so "already vendored at this
// version" is not enough to skip repackaging it. A re-sync of an existing tag
// (the workflow's supported workflow_dispatch path) would otherwise commit
// freshly stamped sources beside an archive still carrying the old ones.
func TestSyncDownstreamReVendorsOnContentChange(t *testing.T) {
	// Vendored at the target version already, but its subcharts and READMEs still
	// advertise the previous release - so only a content signal can trigger this.
	checkout := newCheckout(t, stampVersion)

	if out, err := runSync(t, checkout, stampVersion); err != nil {
		t.Fatalf("first run failed: %v\n%s", err, out)
	}
	// Assert the invocation, not just that one happened: the count alone would
	// stay green if step 3 regressed to a wrong subcommand or re-vendored the
	// wrong chart, which is exactly the contract worth pinning here.
	wantCall := "dependency update " + filepath.Join(checkout, helmDir, "meshery")
	calls := helmCalls(t, checkout)
	if len(calls) != 1 {
		t.Fatalf("a stamp that rewrote the chart must re-vendor it exactly once; helm calls: %v", calls)
	}
	if calls[0] != wantCall {
		t.Errorf("re-vendored with %q, want %q", calls[0], wantCall)
	}

	// A genuine no-op re-run must still skip, or every re-sync churns the
	// Chart.lock timestamp and the archive bytes for nothing.
	if out, err := runSync(t, checkout, stampVersion); err != nil {
		t.Fatalf("second run failed: %v\n%s", err, out)
	}
	if calls := helmCalls(t, checkout); len(calls) != 1 {
		t.Errorf("a no-op re-run re-vendored; step 3 must skip an unchanged chart; helm calls: %v", calls)
	}
}

// TestSyncDownstreamReVendorsOnVersionChange walks the release path a version
// bump takes. It does NOT isolate step 3's version clause: a bump rewrites every
// file in the contract map, so the content clause short-circuits the decision
// first. What it pins is the end-to-end outcome around the repackage - the
// archive vendored under the old name is gone and the new name is in place, so a
// bump cannot leave two archives behind for helm to choose between. The clauses
// the content signal hides are isolated in
// TestSyncDownstreamReVendorsOnMissingOrStaleArtifact.
func TestSyncDownstreamReVendorsOnVersionChange(t *testing.T) {
	checkout := newCheckout(t, stampVersion)

	if out, err := runSync(t, checkout, stampVersion); err != nil {
		t.Fatalf("first run failed: %v\n%s", err, out)
	}
	before := len(helmCalls(t, checkout))

	if out, err := runSync(t, checkout, prereleaseVersion); err != nil {
		t.Fatalf("version bump failed: %v\n%s", err, out)
	}
	if got := len(helmCalls(t, checkout)) - before; got != 1 {
		t.Errorf("a version bump must re-vendor exactly once, got %d further helm calls", got)
	}

	vendored := filepath.Join(checkout, helmDir, "meshery", "charts")
	if _, err := os.Stat(filepath.Join(vendored, "meshery-operator-"+prereleaseVersion+".tgz")); err != nil {
		t.Errorf("the bumped version was not vendored: %v", err)
	}
	if _, err := os.Stat(filepath.Join(vendored, "meshery-operator-"+stampVersion+".tgz")); !os.IsNotExist(err) {
		t.Errorf("the archive from the previous version survived the bump; two archives leave helm a choice")
	}
}

// TestSyncDownstreamReVendorsOnMissingOrStaleArtifact isolates the two clauses
// of step 3's trigger that a content change hides. The chart is stamped once so
// its content settles; every run after that rewrites the same bytes, so the
// content clause cannot fire and only the artifact state can decide. That is the
// repair path for a tree whose sources are stamped at V but whose vendored
// artifact never landed - a half-finished sync, or a hand-reverted archive - and
// without it the next sync would see settled content and skip forever.
//
// Deleting either clause from the script must fail this test; that was checked
// by deleting them.
func TestSyncDownstreamReVendorsOnMissingOrStaleArtifact(t *testing.T) {
	// disturb precedes name so the struct packs its two pointers adjacently
	// (govet fieldalignment); the reader-friendly order is the other way round.
	for _, tc := range []struct {
		disturb func(t *testing.T, parent string)
		name    string
	}{
		{
			disturb: func(t *testing.T, parent string) {
				t.Helper()
				archive := filepath.Join(parent, "charts", "meshery-operator-"+stampVersion+".tgz")
				if err := os.Remove(archive); err != nil {
					t.Fatalf("removing the vendored archive: %v", err)
				}
			},
			name: "vendored archive missing",
		},
		{
			disturb: func(t *testing.T, parent string) {
				t.Helper()
				writeFile(t, filepath.Join(parent, "Chart.lock"),
					"dependencies:\n- name: meshery-operator\n  repository: \"file://../meshery-operator\"\n  version: 0.0.1\n")
			},
			name: "Chart.lock names another version",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkout := newCheckout(t, stampVersion)
			operatorChart := filepath.Join(checkout, helmDir, "meshery-operator")

			if out, err := runSync(t, checkout, stampVersion); err != nil {
				t.Fatalf("first run failed: %v\n%s", err, out)
			}
			settled := snapshot(t, operatorChart)
			before := len(helmCalls(t, checkout))

			// Only the parent chart is disturbed. Nothing under the operator chart
			// moves, so the content clause is out of the picture by construction.
			tc.disturb(t, filepath.Join(checkout, helmDir, "meshery"))

			if out, err := runSync(t, checkout, stampVersion); err != nil {
				t.Fatalf("repair run failed: %v\n%s", err, out)
			}
			if got := len(helmCalls(t, checkout)) - before; got != 1 {
				t.Errorf("step 3 must repair this exactly once, got %d further helm calls", got)
			}
			if !maps.Equal(snapshot(t, operatorChart), settled) {
				t.Error("the repair run rewrote the operator chart, so the content clause could have " +
					"decided the re-vendor and this case no longer isolates the artifact state")
			}
		})
	}
}

// TestSyncDownstreamFailsWhenAStampPatternStopsMatching is the reason the
// assertions exist. A silently-matching-nothing substitution is exactly how the
// README ended up advertising 1.0.0 next to a 1.0.5 Chart.yaml, so a file the
// stamp can no longer reach must fail the release sync rather than pass it.
func TestSyncDownstreamFailsWhenAStampPatternStopsMatching(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rel     string
		old     string
		new     string
		wantMsg string
	}{
		{
			name:    "README image.tag row reformatted",
			rel:     parentChartReadme,
			old:     "| image.tag | string | `\"" + fixtureVersion + "\"`",
			new:     "| image.tag | str | `\"" + fixtureVersion + "\"`",
			wantMsg: "image.tag row was not stamped",
		},
		{
			name:    "README AppVersion badge reformatted",
			rel:     parentChartReadme,
			old:     "![AppVersion: " + fixtureVersion + "](https://img.shields.io/badge/AppVersion-",
			new:     "![App Version: " + fixtureVersion + "](https://img.shields.io/badge/AppVersion-",
			wantMsg: "AppVersion badge was not stamped",
		},
		{
			name:    "values.yaml image tag re-indented",
			rel:     "meshery-operator/values.yaml",
			old:     "  tag: \"" + fixtureVersion + "\"",
			new:     "    tag: \"" + fixtureVersion + "\"",
			wantMsg: "image.tag was not stamped",
		},
		{
			// The one substitution whose silent no-op leaves no trace: with a
			// non-exact constraint helm resolves the stale entry and vendors the
			// PREVIOUS operator archive without complaint, so the sync "succeeds"
			// having shipped the last release.
			name:    "parent dependency entry lost its version key",
			rel:     "meshery/Chart.yaml",
			old:     "  - name: meshery-operator\n    version: " + fixtureVersion + "\n",
			new:     "  - name: meshery-operator\n",
			wantMsg: "meshery-operator dependency version was not stamped",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkout := newCheckout(t, stampVersion)
			path := filepath.Join(checkout, helmDir, tc.rel)

			body := readFile(t, path)
			if !strings.Contains(body, tc.old) {
				t.Fatalf("%s: fixture no longer contains %q; refresh testdata from meshery master", tc.rel, tc.old)
			}
			writeFile(t, path, strings.Replace(body, tc.old, tc.new, 1))

			out, err := runSync(t, checkout, stampVersion)
			if err == nil {
				t.Fatalf("expected a failure when %s can no longer be stamped, got success:\n%s", tc.rel, out)
			}
			if !strings.Contains(out, tc.wantMsg) {
				t.Errorf("failure did not name the unstamped value; want %q in:\n%s", tc.wantMsg, out)
			}
		})
	}
}

// TestSyncDownstreamFailsOnUnreachableSubchart covers the discovery loop's blind
// spot: subcharts are found by walking charts/*/, so a declared dependency that
// is not unpacked as a directory is never reached. Passing quietly there would
// reintroduce the drift in a new shape.
func TestSyncDownstreamFailsOnUnreachableSubchart(t *testing.T) {
	checkout := newCheckout(t, stampVersion)
	path := filepath.Join(checkout, helmDir, "meshery-operator", "Chart.yaml")

	body := readFile(t, path)
	writeFile(t, path, strings.Replace(body,
		"dependencies:\n",
		"dependencies:\n  - name: meshery-newthing\n    version: 0.1.0\n", 1))

	out, err := runSync(t, checkout, stampVersion)
	if err == nil {
		t.Fatalf("expected a failure for an undiscoverable subchart, got success:\n%s", out)
	}
	if !strings.Contains(out, "meshery-newthing") {
		t.Errorf("failure did not name the unstamped dependency:\n%s", out)
	}
}

// TestSyncDownstreamFailsOnUndeclaredSubchart covers the other direction of the
// same cross-check. The walk stamps the operator release onto every chart it
// finds under charts/, so a chart that does not track that release - a vendored
// upstream NATS chart, say, mirroring what this repo keeps under
// pkg/broker/chart - would be relabelled to advertise an application it does not
// install. Skipping it quietly would be no better: that silence is how the
// declared-but-unreachable direction rotted for releases on end.
func TestSyncDownstreamFailsOnUndeclaredSubchart(t *testing.T) {
	checkout := newCheckout(t, stampVersion)

	// Sorts after both declared subcharts, so the run reaches it only once the
	// legitimate ones are stamped - the position where a silent pass is likeliest.
	intruder := filepath.Join(checkout, helmDir, "meshery-operator", "charts", "nats")
	const intruderChart = "apiVersion: v2\nname: nats\nversion: 1.3.10\nappVersion: \"2.11.10\"\n"
	writeFile(t, filepath.Join(intruder, "Chart.yaml"), intruderChart)

	out, err := runSync(t, checkout, stampVersion)
	if err == nil {
		t.Fatalf("expected a failure for an undeclared subchart, got success:\n%s", out)
	}
	if !strings.Contains(out, "nats") || !strings.Contains(out, "not a declared dependency") {
		t.Errorf("failure did not name the undeclared subchart and what to do about it:\n%s", out)
	}
	if got := readFile(t, filepath.Join(intruder, "Chart.yaml")); got != intruderChart {
		t.Errorf("the undeclared subchart was rewritten before the sync refused it:\n%s", got)
	}
}

// TestSyncDownstreamRejectsMovingTags guards the repo-wide "no moving image
// tags" rule at the chart boundary. A published Helm archive is immutable, so an
// appVersion of `stable-latest` advertises a different application from one
// publish to the next - which is the state both subcharts were actually found in.
func TestSyncDownstreamRejectsMovingTags(t *testing.T) {
	for _, version := range []string{"stable-latest", "edge-latest", "latest", "v1.0.5"} {
		t.Run(version, func(t *testing.T) {
			assertVersionRejected(t, version)
		})
	}
}

// TestSyncDownstreamRejectsMalformedVersions covers the other half of the guard.
// Moving tags are the failure it was written for, but a value can be neither a
// moving tag nor a version - and a loose "digits, dots and a suffix" pattern
// waves those through. They are worse than a moving tag in one respect: the
// stamp succeeds and the chart is written, so the first sign of trouble is helm
// or an image pull failing opaquely on a version that never existed.
func TestSyncDownstreamRejectsMalformedVersions(t *testing.T) {
	for _, version := range []string{
		"1.0",         // too few components
		"1.0.5.1",     // too many
		"1.0.5-",      // prerelease marker with no identifier
		"1.0.5-.",     // empty prerelease identifiers
		"1.0.5-rc..1", // empty identifier between dots
		"01.2.3",      // leading zero in a numeric identifier
		"1.02.3",      //
		"1.2.03",      //
		"1.2.3-01",    // leading zero in a numeric prerelease identifier
		"1.2.3+build", // build metadata is not legal in a container image tag
		"",            // empty
		"1.2.x",       // non-numeric component
	} {
		t.Run(version, func(t *testing.T) {
			assertVersionRejected(t, version)
		})
	}
}

// TestSyncDownstreamAcceptsValidSemver is the guard's other side: tightening a
// pattern is only safe if it still admits every version a release can legitimately
// carry, so the prerelease forms the release process can produce are pinned too.
func TestSyncDownstreamAcceptsValidSemver(t *testing.T) {
	for _, version := range []string{"1.0.5", "0.0.0", "10.20.30", "1.2.3-rc.1", "1.2.3-0.3.7", "1.2.3-alpha-1"} {
		t.Run(version, func(t *testing.T) {
			checkout := newCheckout(t, version)
			if out, err := runSync(t, checkout, version); err != nil {
				t.Fatalf("valid version %q was rejected: %v\n%s", version, err, out)
			}
			assertStampedTo(t, checkout, version)
		})
	}
}

// assertVersionRejected runs a stamp that must fail, and checks that the whole
// chart tree was left alone. Refusing is only half of it: a guard that rejected
// the version after writing some of the files would leave exactly the
// half-stamped state this script exists to prevent.
//
// The comparison covers every file, not just the parent Chart.yaml: the stamp
// rewrites values.yaml, three READMEs, both subcharts and the vendored
// dependency chart, so a partial write anywhere else would pass a single-file
// check while leaving the tree inconsistent.
func assertVersionRejected(t *testing.T, version string) {
	t.Helper()

	checkout := newCheckout(t, stampVersion)
	tree := filepath.Join(checkout, helmDir)
	before := snapshot(t, tree)

	out, err := runSync(t, checkout, version)
	if err == nil {
		t.Fatalf("expected %q to be rejected, got success:\n%s", version, out)
	}

	after := snapshot(t, tree)
	for rel, want := range before {
		got, ok := after[rel]
		if !ok {
			t.Errorf("%q was rejected but %s was removed", version, rel)
			continue
		}
		if got != want {
			t.Errorf("%q was rejected but %s was already rewritten:\n%s", version, rel, got)
		}
	}
	for rel := range after {
		if _, ok := before[rel]; !ok {
			t.Errorf("%q was rejected but %s was created", version, rel)
		}
	}
}

// TestReleaseVersionGuardIsShared pins that both release scripts enforce the
// same version set - the whole reason the check lives in hack/lib.
//
// It drives hack/stamp-operator-version.sh directly rather than only
// sync-downstream.sh. Only the rejection path is exercised against the real
// script: the guard runs before that script touches anything, so an invalid
// version is safe, while a valid one would rewrite this repository's own
// Makefile, config/ and bundle/. Acceptance is covered against the sourced
// helper itself, which is the same code both scripts run.
func TestReleaseVersionGuardIsShared(t *testing.T) {
	// argsFor puts the version where each script expects it. sync-downstream
	// takes the checkout path first; the guard runs before that path is read, so
	// a name that does not exist is fine and keeps this test off the filesystem.
	scripts := map[string]func(version string) []string{
		"sync-downstream.sh":        func(v string) []string { return []string{"no-such-checkout", v} },
		"stamp-operator-version.sh": func(v string) []string { return []string{v} },
	}

	// Both scripts must actually source the shared guard. Without this, a future
	// change could reintroduce a local copy and the drift the shared file exists
	// to prevent would be back with every test still green.
	for script := range scripts {
		if body := readFile(t, script); !strings.Contains(body, "lib/release-version.sh") {
			t.Errorf("%s does not source the shared release-version guard", script)
		}
	}

	for _, version := range []string{"stable-latest", "v1.0.5", "01.2.3", "1.2.3-01", "1.0.5-.", "1.0"} {
		t.Run("reject/"+version, func(t *testing.T) {
			for script, argsFor := range scripts {
				out, err := exec.Command("bash", append([]string{script}, argsFor(version)...)...).CombinedOutput() //nolint:gosec // fixed script list
				if err == nil {
					t.Errorf("%s accepted %q:\n%s", script, version, out)
				}
				if !strings.Contains(string(out), version) {
					t.Errorf("%s rejected %q without naming it:\n%s", script, version, out)
				}
			}
		})
	}

	for _, version := range []string{"1.0.5", "0.0.0", "1.2.3-rc.1", "1.2.3-0.3.7"} {
		t.Run("accept/"+version, func(t *testing.T) {
			out, err := exec.Command("bash", "-c",
				`. lib/release-version.sh; require_release_version "$1" "test"`, "_", version).CombinedOutput()
			if err != nil {
				t.Errorf("the shared guard rejected the valid version %q: %v\n%s", version, err, out)
			}
		})
	}
}

// --- helpers ---

func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	for _, rel := range walkFiles(t, src) {
		target := filepath.Join(dst, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(target), err)
		}
		body, err := os.ReadFile(filepath.Join(src, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if err := os.WriteFile(target, body, 0o644); err != nil {
			t.Fatalf("write %s: %v", target, err)
		}
	}
}

// walkFiles lists every regular file under root, as slash-separated paths
// relative to it. .git is skipped so the throwaway repository created by
// newCheckout does not leak into the assertions.
func walkFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("walking %s: %v", root, err)
	}
	return out
}

// snapshot maps every file under root to its contents, for change detection.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	for _, rel := range walkFiles(t, root) {
		out[rel] = readFile(t, filepath.Join(root, rel))
	}
	return out
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(body)
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func run(t *testing.T, dir, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
}

// The tests pass their own KIND_VERSION so a pin bump in the Makefile never
// touches them. The version lines are `kind version` output copied from real
// kind release binaries, so the recipe's version grep meets the format it meets
// in use.
const (
	kindPin       = "v0.32.0"
	kindPinLine   = "kind v0.32.0 go1.26.3 linux/amd64"
	kindOlderLine = "kind v0.20.0 go1.20.4 linux/amd64"
)

// kindDownloadPrefix is where make kind fetches the release for kindPin; the
// OS/ARCH suffix is the host's and is left to the recipe.
const kindDownloadPrefix = "https://kind.sigs.k8s.io/dl/" + kindPin + "/kind-"

// makeKindRun is one `make kind` and what it did.
type makeKindRun struct {
	stdout, stderr string
	err            error
	curlCalls      []curlCall
}

// curlCall is one call of the curl stand-in: the path it was told to write
// with -o, as given, the URL it fetched, and what was at that path when curl
// was called: "file" (a regular file), "link", "other" or "none".
type curlCall struct {
	out, url, found string
}

// kindCheckout stands in for a checkout that make kind runs in: dir is make's
// working directory, so a relative KIND resolves against it; localbin is its
// LOCALBIN, not created yet; outside is an existing directory beside
// LOCALBIN. Both have a space in their name, as a checkout under macOS
// ~/Library/Application Support has in its path.
type kindCheckout struct {
	dir, localbin, outside string
}

func newKindCheckout(t *testing.T) kindCheckout {
	t.Helper()
	dir := t.TempDir()
	c := kindCheckout{
		dir:      dir,
		localbin: filepath.Join(dir, "local bin"),
		outside:  filepath.Join(dir, "own kind"),
	}
	if err := os.MkdirAll(c.outside, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", c.outside, err)
	}
	return c
}

// kindDownload is how the curl stand-in answers make kind's download.
type kindDownload string

const (
	downloadCompletes kindDownload = ""
	// downloadNotFound fails as curl -f does on a 404, writing nothing.
	downloadNotFound kindDownload = "not-found"
	// downloadCutOff fails partway, as a dropped connection or an interrupted
	// transfer does: the first bytes of the kind reach the -o path before curl
	// exits. Its message is curl's own from such a run of make kind.
	downloadCutOff kindDownload = "cut-off"
)

// runMakeKind runs `make kind` against the real Makefile from c.dir, with
// LOCALBIN set to c.localbin and KIND to kind on the command line, and a curl
// stand-in first on PATH that records each call and answers as download says.
// A completed download writes a kind reporting kindPinLine to the -o path
// without the execute bit, so an executable result shows the recipe's own
// chmod ran.
func runMakeKind(t *testing.T, c kindCheckout, kind string, download kindDownload) makeKindRun {
	t.Helper()

	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolving repository root: %v", err)
	}
	stubs := t.TempDir()
	curlLog := filepath.Join(stubs, "curl.log")
	writeFile(t, filepath.Join(stubs, "curl"), `#!/bin/sh
out= url=
while [ $# -gt 0 ]; do
	case "$1" in
	(-*o) out="$2"; shift 2 ;;
	(-*) shift ;;
	(*) url="$1"; shift ;;
	esac
done
if [ -L "$out" ]; then found=link
elif [ -f "$out" ]; then found=file
elif [ -e "$out" ]; then found=other
else found=none
fi
printf '%s\t%s\t%s\n' "$out" "$url" "$found" >> "$CURL_STUB_LOG"
case "$CURL_STUB_DOWNLOAD" in
(not-found)
	echo "curl: (22) The requested URL returned error: 404" >&2
	exit 22 ;;
(cut-off)
	printf '#!/bin/sh\necho "kind v0' > "$out"
	echo "curl: (28) Operation timed out after 1762 milliseconds with 418359 out of 9964754 bytes received" >&2
	exit 28 ;;
esac
printf '#!/bin/sh\necho "%s"\n' "$CURL_STUB_KIND_LINE" > "$out"
`)
	if err := os.Chmod(filepath.Join(stubs, "curl"), 0o755); err != nil {
		t.Fatalf("chmod curl stand-in: %v", err)
	}

	cmd := exec.Command("make", "--no-print-directory", "-f", filepath.Join(root, "Makefile"), "kind",
		"LOCALBIN="+c.localbin, "KIND="+kind, "KIND_VERSION="+kindPin)
	cmd.Dir = c.dir
	// A later PATH entry in Env wins over the inherited one.
	cmd.Env = append(childMakeEnv(),
		"PATH="+stubs+string(os.PathListSeparator)+os.Getenv("PATH"),
		"CURL_STUB_LOG="+curlLog,
		"CURL_STUB_DOWNLOAD="+string(download),
		"CURL_STUB_KIND_LINE="+kindPinLine,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	run := makeKindRun{err: cmd.Run(), stdout: stdout.String(), stderr: stderr.String()}

	var exitErr *exec.ExitError
	if run.err != nil && !errors.As(run.err, &exitErr) {
		t.Fatalf("running make: %v", run.err)
	}
	if body, err := os.ReadFile(curlLog); err == nil {
		for _, line := range strings.Split(strings.TrimSuffix(string(body), "\n"), "\n") {
			fields := strings.SplitN(line, "\t", 3)
			if len(fields) != 3 {
				t.Fatalf("curl log line %q has %d fields, want 3", line, len(fields))
			}
			run.curlCalls = append(run.curlCalls, curlCall{out: fields[0], url: fields[1], found: fields[2]})
		}
	} else if !os.IsNotExist(err) {
		t.Fatalf("reading curl log: %v", err)
	}
	return run
}

// childMakeEnv is this process's environment without an enclosing make's
// flags. Under `make test`, MAKEFLAGS carries that make's options to every
// make below it: `make -i test` would have the child ignore the failures these
// tests expect.
func childMakeEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		switch strings.SplitN(kv, "=", 2)[0] {
		case "MAKEFLAGS", "MFLAGS", "MAKELEVEL", "MAKEOVERRIDES", "GNUMAKEFLAGS":
			continue
		}
		env = append(env, kv)
	}
	return env
}

// writeKind writes a kind stand-in at path that prints versionLine for any
// arguments, with the given mode.
func writeKind(t *testing.T, path, versionLine string, mode os.FileMode) {
	t.Helper()
	writeFile(t, path, "#!/bin/sh\necho \""+versionLine+"\"\n")
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

// linkOwnKind writes an older kind at c.outside/kind, as a developer's own
// kind installed elsewhere, and makes c.localbin/kind a symlink to it. It
// returns the linked file's path.
func linkOwnKind(t *testing.T, c kindCheckout) string {
	t.Helper()
	own := filepath.Join(c.outside, "kind")
	writeKind(t, own, kindOlderLine, 0o755)
	if err := os.MkdirAll(c.localbin, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", c.localbin, err)
	}
	if err := os.Symlink(own, filepath.Join(c.localbin, "kind")); err != nil {
		t.Fatalf("symlink %s: %v", filepath.Join(c.localbin, "kind"), err)
	}
	return own
}

// resolvedDir is dir with every symlink in it resolved, as pwd -P gives it.
func resolvedDir(t *testing.T, dir string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("resolving %s: %v", dir, err)
	}
	return resolved
}

// assertDownloadedBesideKind fails the test unless run made one download of
// the pinned kind, to a file other than kind in c.localbin that was already a
// regular file when curl was called. A file of its own beside kind makes
// moving it over kind a rename within one directory, and means curl never
// opens kind, which may be a link to the developer's file. The file existing
// before curl runs shows make created it for the download: a name left for
// curl to create is one a link could already occupy, which curl would follow.
func assertDownloadedBesideKind(t *testing.T, c kindCheckout, run makeKindRun) {
	t.Helper()
	if len(run.curlCalls) != 1 || !strings.HasPrefix(run.curlCalls[0].url, kindDownloadPrefix) {
		t.Fatalf("curl calls = %q, want one download of %s*", run.curlCalls, kindDownloadPrefix)
	}
	download := run.curlCalls[0].out
	if !filepath.IsAbs(download) {
		download = filepath.Join(c.dir, download)
	}
	if resolvedDir(t, filepath.Dir(download)) != resolvedDir(t, c.localbin) || filepath.Base(download) == "kind" {
		t.Errorf("curl wrote to %s, want a file other than kind in %s", run.curlCalls[0].out, c.localbin)
	}
	if found := run.curlCalls[0].found; found != "file" {
		t.Errorf("curl was handed %s with %s at that path, want a regular file make created for the download", run.curlCalls[0].out, found)
	}
}

// assertPinnedKindAt fails the test unless path is a regular file, not a
// link, with mode 755, that runs and reports kindPinLine.
func assertPinnedKindAt(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o755 {
		t.Errorf("%s is %v after the install, want a regular file with mode 755", path, info.Mode())
	}
	out, err := exec.Command(path, "version").Output()
	if err != nil {
		t.Fatalf("running the installed kind: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != kindPinLine {
		t.Errorf("installed kind reports %q, want %q", got, kindPinLine)
	}
}

// assertOnlyKindIn fails the test when dir holds anything besides kind, such as
// a download make kind left behind.
func assertOnlyKindIn(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 1 || names[0] != "kind" {
		t.Errorf("%s holds %q, want only kind", dir, names)
	}
}

// TestMakeKindUsesAnOverrideOutsideBinAsSupplied is the regression test for
// make kind downloading the pinned kind over a KIND the developer pointed at
// their own binary outside bin/. Such a path is used as supplied: a note when
// it reports another version, silence at the pin, and never a download. A
// path that reaches outside bin/ through bin/.. is outside too: inside or
// outside is decided on resolved directories, not on the path's text.
func TestMakeKindUsesAnOverrideOutsideBinAsSupplied(t *testing.T) {
	for _, tc := range []struct {
		// spell is how KIND names outside/kind; nil names it by its
		// absolute path.
		spell             func(c kindCheckout) string
		name, versionLine string
		wantNote          bool
	}{
		{name: "older version", versionLine: kindOlderLine, wantNote: true},
		{name: "pinned version", versionLine: kindPinLine, wantNote: false},
		{
			name: "older version through LOCALBIN/..", versionLine: kindOlderLine, wantNote: true,
			spell: func(c kindCheckout) string {
				return c.localbin + "/../" + filepath.Base(c.outside) + "/kind"
			},
		},
		{
			name: "older version through a relative bin/..", versionLine: kindOlderLine, wantNote: true,
			spell: func(c kindCheckout) string {
				return filepath.Base(c.localbin) + "/../" + filepath.Base(c.outside) + "/kind"
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newKindCheckout(t)
			path := filepath.Join(c.outside, "kind")
			writeKind(t, path, tc.versionLine, 0o755)
			before := readFile(t, path)
			kind := path
			if tc.spell != nil {
				kind = tc.spell(c)
			}

			run := runMakeKind(t, c, kind, downloadCompletes)

			if run.err != nil {
				t.Fatalf("make kind failed: %v\nstdout:\n%s\nstderr:\n%s", run.err, run.stdout, run.stderr)
			}
			note := "Using " + kind + " as supplied; it does not report the pinned " + kindPin
			if tc.wantNote && !strings.Contains(run.stdout, note) {
				t.Errorf("stdout = %q, want it to contain %q", run.stdout, note)
			}
			if !tc.wantNote && run.stdout != "" {
				t.Errorf("stdout = %q, want nothing for a kind at the pin", run.stdout)
			}
			if got := readFile(t, path); got != before {
				t.Errorf("the supplied kind was rewritten:\n%s", got)
			}
			if len(run.curlCalls) != 0 {
				t.Errorf("curl was called for a supplied kind: %q", run.curlCalls)
			}
			if _, err := os.Stat(filepath.Join(c.localbin, "kind")); !os.IsNotExist(err) {
				t.Errorf("make kind created a kind in LOCALBIN (stat error %v)", err)
			}
		})
	}
}

// TestMakeKindRejectsAnOverrideOutsideBinThatIsNotExecutable covers the error
// half of the same rule: a KIND outside bin/ that is missing, not executable,
// or a directory (which test -x accepts when it is searchable) fails make kind
// with a message naming the path, instead of being downloaded into or passed
// off as a kind.
func TestMakeKindRejectsAnOverrideOutsideBinThatIsNotExecutable(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode os.FileMode // 0 leaves the path missing
	}{
		{name: "missing file", mode: 0},
		{name: "file without the execute bit", mode: 0o644},
		{name: "directory", mode: os.ModeDir | 0o755},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newKindCheckout(t)
			kind := filepath.Join(c.outside, "kind")
			switch {
			case tc.mode.IsDir():
				if err := os.Mkdir(kind, tc.mode.Perm()); err != nil {
					t.Fatalf("mkdir %s: %v", kind, err)
				}
				if err := os.Chmod(kind, tc.mode.Perm()); err != nil {
					t.Fatalf("chmod %s: %v", kind, err)
				}
			case tc.mode != 0:
				writeKind(t, kind, kindOlderLine, tc.mode)
			}

			run := runMakeKind(t, c, kind, downloadCompletes)

			if run.err == nil {
				t.Fatalf("make kind succeeded, want a failure\nstdout:\n%s", run.stdout)
			}
			if want := kind + " is outside " + c.localbin + " and is not an executable file"; !strings.Contains(run.stderr, want) {
				t.Errorf("stderr = %q, want it to contain %q", run.stderr, want)
			}
			if len(run.curlCalls) != 0 {
				t.Errorf("curl was called for a supplied kind: %q", run.curlCalls)
			}
			info, err := os.Stat(kind)
			switch {
			case tc.mode == 0 && !os.IsNotExist(err):
				t.Errorf("make kind created the missing override (stat error %v)", err)
			case tc.mode != 0 && err != nil:
				t.Errorf("the supplied path is gone: %v", err)
			case tc.mode != 0 && info.Mode()&(os.ModeDir|os.ModePerm) != tc.mode:
				t.Errorf("the supplied path's mode changed from %v to %v", tc.mode, info.Mode())
			}
		})
	}
}

// TestMakeKindInstallsThePinInsideBin keeps the default path working: a kind
// in bin/ that is missing or reports another version is downloaded at the pin,
// as docs/development.md promises for every install target. A relative ./ or
// symlinked spelling of bin/ is still bin/, as the resolved-directory rule in
// TestMakeKindUsesAnOverrideOutsideBinAsSupplied has it. A bin/kind that is a
// symlink to the developer's own kind elsewhere is the regression case for
// make kind writing the download through the link into that file: the link is
// replaced by the pinned kind and the file it pointed to is left as it was.
func TestMakeKindInstallsThePinInsideBin(t *testing.T) {
	for _, tc := range []struct {
		// spell is how KIND names localbin/kind; nil names it by its
		// absolute path.
		spell        func(t *testing.T, c kindCheckout) string
		name         string
		existingLine string
		// linked makes localbin/kind a symlink to an older kind outside
		// it instead of writing existingLine there.
		linked bool
	}{
		{name: "missing kind", existingLine: ""},
		{name: "older kind", existingLine: kindOlderLine},
		{
			name: "older kind spelled ./bin/kind", existingLine: kindOlderLine,
			spell: func(_ *testing.T, c kindCheckout) string {
				return "./" + filepath.Base(c.localbin) + "/kind"
			},
		},
		{
			name: "older kind through a symlink to bin/", existingLine: kindOlderLine,
			spell: func(t *testing.T, c kindCheckout) string {
				link := filepath.Join(c.dir, "linked bin")
				if err := os.Symlink(c.localbin, link); err != nil {
					t.Fatalf("symlink %s: %v", link, err)
				}
				return filepath.Join(link, "kind")
			},
		},
		{name: "bin/kind a symlink to the developer's older kind", linked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newKindCheckout(t)
			path := filepath.Join(c.localbin, "kind")
			own, ownBefore := "", ""
			switch {
			case tc.linked:
				own = linkOwnKind(t, c)
				ownBefore = readFile(t, own)
			case tc.existingLine != "":
				writeKind(t, path, tc.existingLine, 0o755)
			}
			kind := path
			if tc.spell != nil {
				kind = tc.spell(t, c)
			}

			run := runMakeKind(t, c, kind, downloadCompletes)

			if run.err != nil {
				t.Fatalf("make kind failed: %v\nstdout:\n%s\nstderr:\n%s", run.err, run.stdout, run.stderr)
			}
			assertDownloadedBesideKind(t, c, run)
			assertPinnedKindAt(t, path)
			if tc.linked && readFile(t, own) != ownBefore {
				t.Errorf("the developer's kind that bin/kind linked to was rewritten:\n%s", readFile(t, own))
			}
			assertOnlyKindIn(t, c.localbin)
		})
	}
}

// TestMakeKindFailsWhenTheDownloadFails covers a failed download over an older
// kind in bin/, as a regular file or as a symlink to the developer's own kind:
// make kind fails rather than exit 0, the older kind (and a link and the file
// it points to) stays exactly as it was, and no partial download is left in
// bin/. A transfer cut off partway is the case that wrote part of the new kind
// over the older one when curl wrote to bin/kind itself.
func TestMakeKindFailsWhenTheDownloadFails(t *testing.T) {
	for _, tc := range []struct {
		name     string
		download kindDownload
		linked   bool
	}{
		{name: "404 over an older kind", download: downloadNotFound},
		{name: "404 over a symlink to the developer's older kind", download: downloadNotFound, linked: true},
		{name: "transfer cut off over an older kind", download: downloadCutOff},
		{name: "transfer cut off over a symlink to the developer's older kind", download: downloadCutOff, linked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newKindCheckout(t)
			kind := filepath.Join(c.localbin, "kind")
			older := kind
			if tc.linked {
				older = linkOwnKind(t, c)
			} else {
				writeKind(t, kind, kindOlderLine, 0o755)
			}
			before := readFile(t, older)

			run := runMakeKind(t, c, kind, tc.download)

			if run.err == nil {
				t.Fatalf("make kind succeeded after a failed download\nstdout:\n%s", run.stdout)
			}
			if len(run.curlCalls) != 1 {
				t.Errorf("curl calls = %q, want one download attempt", run.curlCalls)
			}
			if tc.linked {
				if target, err := os.Readlink(kind); err != nil || target != older {
					t.Errorf("bin/kind no longer links to %s (link %q, error %v)", older, target, err)
				}
			}
			if got := readFile(t, older); got != before {
				t.Errorf("the older kind was rewritten:\n%s", got)
			}
			assertOnlyKindIn(t, c.localbin)
		})
	}
}

// TestMakeKindRefusesADirectoryAtBinKind keeps a directory at bin/kind, or a
// symlink there to one, failing make kind without touching it, as it did when
// curl could not write to that path: moving the download onto a directory
// would put it inside the directory and succeed.
func TestMakeKindRefusesADirectoryAtBinKind(t *testing.T) {
	for _, tc := range []struct {
		name   string
		linked bool
	}{
		{name: "plain directory"},
		{name: "symlink to a directory", linked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newKindCheckout(t)
			kind := filepath.Join(c.localbin, "kind")
			dir := kind
			if tc.linked {
				dir = filepath.Join(c.outside, "tools")
			}
			writeFile(t, filepath.Join(dir, "note"), "keep\n")
			if tc.linked {
				if err := os.MkdirAll(c.localbin, 0o755); err != nil {
					t.Fatalf("mkdir %s: %v", c.localbin, err)
				}
				if err := os.Symlink(dir, kind); err != nil {
					t.Fatalf("symlink %s: %v", kind, err)
				}
			}

			run := runMakeKind(t, c, kind, downloadCompletes)

			if run.err == nil {
				t.Fatalf("make kind succeeded with a directory at bin/kind\nstdout:\n%s", run.stdout)
			}
			if want := kind + " is a directory; remove it to install kind " + kindPin; !strings.Contains(run.stderr, want) {
				t.Errorf("stderr = %q, want it to contain %q", run.stderr, want)
			}
			if len(run.curlCalls) != 0 {
				t.Errorf("curl was called for a directory at bin/kind: %q", run.curlCalls)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("reading %s: %v", dir, err)
			}
			if len(entries) != 1 || entries[0].Name() != "note" {
				t.Errorf("%s holds %v, want only note", dir, entries)
			}
			assertOnlyKindIn(t, c.localbin)
		})
	}
}

// The go-install-versioned tests run `make kustomize`, one of the install
// targets built on that macro, with their own KUSTOMIZE_VERSION so a pin bump
// never touches them. The version lines are `kustomize version` output of real
// releases, the format the macro's version grep meets in use.
const (
	kustomizePin       = "v5.8.1"
	kustomizePinLine   = "v5.8.1"
	kustomizeOlderLine = "v5.4.3"
)

// makeInstallRun is one `make kustomize` in the repository root.
type makeInstallRun struct {
	stdout, stderr string
	err            error
	goInstalls     []string
}

// runMakeKustomize runs `make kustomize` against the real Makefile with
// LOCALBIN and KUSTOMIZE set on the command line. A go stand-in first on PATH
// records each `go install` and installs nothing, so a case wrongly sent to the
// install branch fails at once on the macro's own test -x, with no download and
// no retry wait; every other go command, such as the Makefile's go env, runs
// the real go.
func runMakeKustomize(t *testing.T, localbin, kustomize string) makeInstallRun {
	t.Helper()

	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolving repository root: %v", err)
	}
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("finding go: %v", err)
	}
	stubs := t.TempDir()
	goLog := filepath.Join(stubs, "go.log")
	writeFile(t, filepath.Join(stubs, "go"), `#!/bin/sh
if [ "$1" = install ]; then
	printf '%s\n' "$*" >> "$GO_STUB_LOG"
	exit 0
fi
exec "$GO_STUB_REAL" "$@"
`)
	if err := os.Chmod(filepath.Join(stubs, "go"), 0o755); err != nil {
		t.Fatalf("chmod go stand-in: %v", err)
	}

	cmd := exec.Command("make", "--no-print-directory", "-C", root, "kustomize",
		"LOCALBIN="+localbin, "KUSTOMIZE="+kustomize, "KUSTOMIZE_VERSION="+kustomizePin)
	// A later PATH entry in Env wins over the inherited one.
	cmd.Env = append(childMakeEnv(),
		"PATH="+stubs+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GO_STUB_LOG="+goLog,
		"GO_STUB_REAL="+realGo,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	run := makeInstallRun{err: cmd.Run(), stdout: stdout.String(), stderr: stderr.String()}

	var exitErr *exec.ExitError
	if run.err != nil && !errors.As(run.err, &exitErr) {
		t.Fatalf("running make: %v", run.err)
	}
	if body, err := os.ReadFile(goLog); err == nil {
		run.goInstalls = strings.Split(strings.TrimSpace(string(body)), "\n")
	} else if !os.IsNotExist(err) {
		t.Fatalf("reading go log: %v", err)
	}
	return run
}

// writeKustomize writes a kustomize stand-in at path that prints versionLine
// for any arguments, with the given mode.
func writeKustomize(t *testing.T, path, versionLine string, mode os.FileMode) {
	t.Helper()
	writeFile(t, path, "#!/bin/sh\necho \""+versionLine+"\"\n")
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

// installDirs returns a LOCALBIN that does not exist yet and an existing
// directory beside it, both with a space in their path, as a checkout under
// macOS ~/Library/Application Support has.
func installDirs(t *testing.T) (localbin, outside string) {
	t.Helper()
	dir := t.TempDir()
	outside = filepath.Join(dir, "own tools")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", outside, err)
	}
	return filepath.Join(dir, "local bin"), outside
}

// assertNothingInstalled checks that a run neither called go install nor left
// a kustomize in LOCALBIN.
func assertNothingInstalled(t *testing.T, run makeInstallRun, localbin string) {
	t.Helper()
	if len(run.goInstalls) != 0 {
		t.Errorf("go install was called for a supplied kustomize: %q", run.goInstalls)
	}
	if _, err := os.Stat(filepath.Join(localbin, "kustomize")); !os.IsNotExist(err) {
		t.Errorf("make kustomize created a kustomize in LOCALBIN (stat error %v)", err)
	}
}

// TestMakeInstallTargetUsesAnOverrideOutsideBinAsSupplied is the regression
// test for the install targets deleting a KUSTOMIZE (likewise CONTROLLER_GEN,
// GOLANGCI_LINT, SETUP_ENVTEST) that the developer pointed at their own binary
// outside bin/, then installing the pin into bin/ and failing. Such a path is
// used as supplied: a note when it reports another version, silence at the pin,
// and never an install. A path that passes through LOCALBIN on its way out of
// it, LOCALBIN/../tool, is outside too and must not be deleted.
func TestMakeInstallTargetUsesAnOverrideOutsideBinAsSupplied(t *testing.T) {
	for _, tc := range []struct {
		name, versionLine string
		throughLocalbin   bool
		wantNote          bool
	}{
		{name: "older version", versionLine: kustomizeOlderLine, wantNote: true},
		{name: "pinned version", versionLine: kustomizePinLine, wantNote: false},
		{name: "spelled through LOCALBIN/..", versionLine: kustomizeOlderLine, throughLocalbin: true, wantNote: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localbin, outside := installDirs(t)
			kustomize := filepath.Join(outside, "kustomize")
			writeKustomize(t, kustomize, tc.versionLine, 0o755)
			before := readFile(t, kustomize)
			// Plain concatenation: filepath.Join would clean the .. away.
			supplied := kustomize
			if tc.throughLocalbin {
				supplied = localbin + "/../" + filepath.Base(outside) + "/kustomize"
			}

			run := runMakeKustomize(t, localbin, supplied)

			if run.err != nil {
				t.Fatalf("make kustomize failed: %v\nstdout:\n%s\nstderr:\n%s", run.err, run.stdout, run.stderr)
			}
			note := "Using " + supplied + " as supplied; it does not report the pinned " + kustomizePin
			if tc.wantNote && !strings.Contains(run.stdout, note) {
				t.Errorf("stdout = %q, want it to contain %q", run.stdout, note)
			}
			if !tc.wantNote && run.stdout != "" {
				t.Errorf("stdout = %q, want nothing for a kustomize at the pin", run.stdout)
			}
			if got, err := os.ReadFile(kustomize); err != nil {
				t.Errorf("the supplied kustomize is gone: %v", err)
			} else if string(got) != before {
				t.Errorf("the supplied kustomize was rewritten:\n%s", got)
			}
			assertNothingInstalled(t, run, localbin)
		})
	}
}

// TestMakeInstallTargetRejectsAnOverrideOutsideBinThatIsNotAnExecutableFile
// covers the error half of the same rule: a KUSTOMIZE outside bin/ that is
// missing, not executable or a directory fails with a message naming the path,
// instead of being installed into or used. A directory is its own case because
// test -x alone passes it: it is searchable.
func TestMakeInstallTargetRejectsAnOverrideOutsideBinThatIsNotAnExecutableFile(t *testing.T) {
	for _, tc := range []struct {
		prepare func(t *testing.T, path string)
		name    string
	}{
		{name: "missing file", prepare: func(*testing.T, string) {}},
		{name: "file without the execute bit", prepare: func(t *testing.T, path string) {
			writeKustomize(t, path, kustomizeOlderLine, 0o644)
		}},
		{name: "directory", prepare: func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", path, err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localbin, outside := installDirs(t)
			kustomize := filepath.Join(outside, "kustomize")
			tc.prepare(t, kustomize)
			before, statErr := os.Stat(kustomize)

			run := runMakeKustomize(t, localbin, kustomize)

			if run.err == nil {
				t.Fatalf("make kustomize succeeded, want a failure\nstdout:\n%s", run.stdout)
			}
			if want := kustomize + " is outside " + localbin + " and is not an executable file"; !strings.Contains(run.stderr, want) {
				t.Errorf("stderr = %q, want it to contain %q", run.stderr, want)
			}
			after, err := os.Stat(kustomize)
			switch {
			case statErr != nil && !os.IsNotExist(err):
				t.Errorf("make kustomize created the missing override (stat error %v)", err)
			case statErr == nil && err != nil:
				t.Errorf("the supplied path is gone: %v", err)
			case statErr == nil && after.Mode() != before.Mode():
				t.Errorf("the supplied path's mode changed from %v to %v", before.Mode(), after.Mode())
			}
			assertNothingInstalled(t, run, localbin)
		})
	}
}

// deployImage is the IMG the make deploy and make bundle tests pass, so the
// release image the Makefile pins never reaches them.
const deployImage = "example.com/meshery-operator:test"

// kustomizeName is kustomize's file name in every directory the make deploy
// and make bundle tests put it, and the Makefile target that installs it.
const kustomizeName = "kustomize"

// deployKustomize is the kustomize stand-in the make deploy and make bundle
// tests run. It reports the pin, and every call but the version probe appends
// the directory it ran in, as pwd -P reports it, and its arguments to
// $KUSTOMIZE_STUB_LOG.
const deployKustomize = `#!/bin/sh
if [ "$1" = version ]; then
	echo "` + kustomizePinLine + `"
	exit 0
fi
printf '%s|%s\n' "$(pwd -P)" "$*" >> "$KUSTOMIZE_STUB_LOG"
`

// deployCheckout stands in for a checkout that make deploy and make bundle run
// in: dir, make's working directory, has a space in its path as a checkout
// under macOS ~/Library/Application Support does, and holds config/manager for
// the recipes to change into. The deployKustomize stand-in sits in the default
// LOCALBIN, dir/bin, and in tools, outside LOCALBIN, so the install target uses
// either as it is; log is where it records its calls. controllerGen does
// nothing, for the manifests prerequisite.
type deployCheckout struct {
	dir, tools, controllerGen, log string
}

func newDeployCheckout(t *testing.T) deployCheckout {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "meshery operator")
	c := deployCheckout{
		dir:           dir,
		tools:         filepath.Join(dir, "own tools"),
		controllerGen: filepath.Join(dir, "own tools", "controller-gen"),
		log:           filepath.Join(t.TempDir(), "kustomize.log"),
	}
	if err := os.MkdirAll(filepath.Join(dir, "config", "manager"), 0o755); err != nil {
		t.Fatalf("mkdir config/manager: %v", err)
	}
	for path, body := range map[string]string{
		filepath.Join(dir, "bin", kustomizeName): deployKustomize,
		filepath.Join(c.tools, kustomizeName):    deployKustomize,
		c.controllerGen:                          "#!/bin/sh\n",
	} {
		writeFile(t, path, body)
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatalf("chmod %s: %v", path, err)
		}
	}
	return c
}

// runMakeDeployTarget runs target against the real Makefile from c.dir, with
// KUSTOMIZE set to kustomize and makeArgs on the command line, and returns
// make's error and combined output with the kustomize calls c.log recorded.
// kubectl and operator-sdk stand-ins first on PATH read their input and do
// nothing else, so no cluster or bundle tooling is needed; a go stand-in
// installs nothing, so a case wrongly sent to an install fails at once with no
// download. The deployKustomize stand-in is on PATH too, for a KUSTOMIZE given
// as a bare name.
func runMakeDeployTarget(t *testing.T, c deployCheckout, target, kustomize string, makeArgs ...string) (calls []string, out string, runErr error) {
	t.Helper()

	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolving repository root: %v", err)
	}
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("finding go: %v", err)
	}
	stubs := t.TempDir()
	for name, body := range map[string]string{
		kustomizeName:  deployKustomize,
		"kubectl":      "#!/bin/sh\nexec cat >/dev/null\n",
		"operator-sdk": "#!/bin/sh\nexec cat >/dev/null\n",
		"go":           "#!/bin/sh\n[ \"$1\" = install ] && exit 0\nexec \"$GO_STUB_REAL\" \"$@\"\n",
	} {
		path := filepath.Join(stubs, name)
		writeFile(t, path, body)
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatalf("chmod %s stand-in: %v", name, err)
		}
	}

	args := append([]string{"--no-print-directory", "-f", filepath.Join(root, "Makefile"), target,
		"KUSTOMIZE=" + kustomize, "KUSTOMIZE_VERSION=" + kustomizePin,
		"CONTROLLER_GEN=" + c.controllerGen,
		"OPERATOR_SDK=" + filepath.Join(stubs, "operator-sdk"),
		"IMG=" + deployImage}, makeArgs...)
	cmd := exec.Command("make", args...)
	cmd.Dir = c.dir
	// A later PATH entry in Env wins over the inherited one.
	cmd.Env = append(childMakeEnv(),
		"PATH="+stubs+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GO_STUB_REAL="+realGo,
		"KUSTOMIZE_STUB_LOG="+c.log,
	)
	body, runErr := cmd.CombinedOutput()

	var exitErr *exec.ExitError
	if runErr != nil && !errors.As(runErr, &exitErr) {
		t.Fatalf("running make: %v", runErr)
	}
	if log, err := os.ReadFile(c.log); err == nil {
		calls = strings.Split(strings.TrimSpace(string(log)), "\n")
	} else if !os.IsNotExist(err) {
		t.Fatalf("reading kustomize log: %v", err)
	}
	return calls, string(body), runErr
}

// TestMakeDeployAndBundleRunKustomizeEditFromConfigManager is the regression
// test for make deploy and make bundle failing with "No such file or
// directory" on a relative KUSTOMIZE such as bin/kustomize: both run
// kustomize edit set image after cd config/manager, where the relative path no
// longer names the file. A relative KUSTOMIZE counts from the checkout root, as
// it does for every other recipe, and an absolute one keeps working as it
// already did. A bare name with no slash stays a PATH lookup in both
// directories, as the shell makes it everywhere else. The install check
// (make kustomize) reads a bare name as a file in the checkout root, so that
// case skips it with -o kustomize to reach the recipe lines.
func TestMakeDeployAndBundleRunKustomizeEditFromConfigManager(t *testing.T) {
	for _, target := range []struct{ name, buildDir string }{
		{name: "deploy", buildDir: "config/default"},
		{name: "bundle", buildDir: "config/manifests"},
	} {
		for _, tc := range []struct {
			spell    func(c deployCheckout) string
			name     string
			makeArgs []string
		}{
			{name: "relative bin/kustomize", spell: func(deployCheckout) string { return "bin/kustomize" }},
			{name: "relative path with a space outside bin/", spell: func(deployCheckout) string { return "own tools/kustomize" }},
			{name: "absolute path", spell: func(c deployCheckout) string { return filepath.Join(c.tools, kustomizeName) }},
			{name: "bare name from PATH", spell: func(deployCheckout) string { return kustomizeName }, makeArgs: []string{"-o", kustomizeName}},
		} {
			t.Run("make "+target.name+", "+tc.name, func(t *testing.T) {
				c := newDeployCheckout(t)
				resolved, err := filepath.EvalSymlinks(c.dir)
				if err != nil {
					t.Fatalf("resolving %s: %v", c.dir, err)
				}

				calls, out, err := runMakeDeployTarget(t, c, target.name, tc.spell(c), tc.makeArgs...)

				if err != nil {
					t.Fatalf("make %s failed: %v\n%s", target.name, err, out)
				}
				want := []string{
					filepath.Join(resolved, "config", "manager") + "|edit set image meshery/meshery-operator=" + deployImage,
					resolved + "|build " + target.buildDir,
				}
				if !slices.Equal(calls, want) {
					t.Errorf("kustomize calls = %q, want %q\nmake output:\n%s", calls, want, out)
				}
			})
		}
	}
}

const (
	operatorSDKPin     = "v1.42.3"
	operatorSDKPinLine = `operator-sdk version: "v1.42.3", commit: "0000000"`
)

func runMakeOperatorSDK(t *testing.T, c kindCheckout, sdkPath string) makeKindRun {
	t.Helper()

	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolving repository root: %v", err)
	}
	stubs := t.TempDir()
	curlLog := filepath.Join(stubs, "curl.log")
	writeFile(t, filepath.Join(stubs, "curl"), `#!/bin/sh
out= url=
while [ $# -gt 0 ]; do
	case "$1" in
	(-*o) out="$2"; shift 2 ;;
	(-*) shift ;;
	(*) url="$1"; shift ;;
	esac
done
printf '%s\t%s\tstub\n' "$out" "$url" >> "$CURL_STUB_LOG"
printf '#!/bin/sh\necho "%s"\n' "$CURL_STUB_SDK_LINE" > "$out"
`)
	if err := os.Chmod(filepath.Join(stubs, "curl"), 0o755); err != nil {
		t.Fatalf("chmod curl stand-in: %v", err)
	}

	cmd := exec.Command("make", "--no-print-directory", "-f", filepath.Join(root, "Makefile"), "operator-sdk",
		"LOCALBIN="+c.localbin, "OPERATOR_SDK="+sdkPath, "OPERATOR_SDK_VERSION="+operatorSDKPin)
	cmd.Dir = c.dir
	cmd.Env = append(childMakeEnv(),
		"PATH="+stubs+string(os.PathListSeparator)+os.Getenv("PATH"),
		"CURL_STUB_LOG="+curlLog,
		"CURL_STUB_SDK_LINE="+operatorSDKPinLine,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	run := makeKindRun{err: cmd.Run(), stdout: stdout.String(), stderr: stderr.String()}

	var exitErr *exec.ExitError
	if run.err != nil && !errors.As(run.err, &exitErr) {
		t.Fatalf("running make: %v", run.err)
	}
	if body, err := os.ReadFile(curlLog); err == nil {
		for _, line := range strings.Split(strings.TrimSuffix(string(body), "\n"), "\n") {
			fields := strings.SplitN(line, "\t", 3)
			if len(fields) == 3 {
				run.curlCalls = append(run.curlCalls, curlCall{out: fields[0], url: fields[1], found: fields[2]})
			}
		}
	} else if !os.IsNotExist(err) {
		t.Fatalf("reading curl log: %v", err)
	}
	return run
}

func TestMakefileOperatorSDKLocalBin(t *testing.T) {
	const (
		sdkBinName        = "operator-sdk"
		sdkDownloadPrefix = "https://github.com/operator-framework/operator-sdk/releases/download/v1.42.3/operator-sdk_"
	)

	t.Run("downloads into LOCALBIN when missing", func(t *testing.T) {
		c := newKindCheckout(t)
		target := filepath.Join(c.localbin, sdkBinName)
		run := runMakeOperatorSDK(t, c, target)
		if run.err != nil {
			t.Fatalf("make operator-sdk failed: %v\n%s%s", run.err, run.stdout, run.stderr)
		}
		if len(run.curlCalls) != 1 || !strings.HasPrefix(run.curlCalls[0].url, sdkDownloadPrefix) {
			t.Fatalf("curl calls = %q, want one download of %s*", run.curlCalls, sdkDownloadPrefix)
		}
		info, err := os.Stat(target)
		if err != nil || info.Mode()&0o111 == 0 {
			t.Fatalf("installed operator-sdk missing or not executable: err=%v", err)
		}
	})

	t.Run("skips download when pinned version already present", func(t *testing.T) {
		c := newKindCheckout(t)
		target := filepath.Join(c.localbin, sdkBinName)
		writeFile(t, target, "#!/bin/sh\necho '"+operatorSDKPinLine+"'\n")
		if err := os.Chmod(target, 0o755); err != nil {
			t.Fatal(err)
		}
		run := runMakeOperatorSDK(t, c, target)
		if run.err != nil || len(run.curlCalls) != 0 {
			t.Fatalf("expected no-op with 0 curl calls, got err=%v calls=%q", run.err, run.curlCalls)
		}
	})

	t.Run("redownloads when existing binary reports substring version v1.42.30", func(t *testing.T) {
		c := newKindCheckout(t)
		target := filepath.Join(c.localbin, sdkBinName)
		writeFile(t, target, "#!/bin/sh\necho 'operator-sdk version: \"v1.42.30\"'\n")
		if err := os.Chmod(target, 0o755); err != nil {
			t.Fatal(err)
		}
		run := runMakeOperatorSDK(t, c, target)
		if run.err != nil || len(run.curlCalls) != 1 {
			t.Fatalf("expected redownload for v1.42.30 substring mismatch, got err=%v calls=%q", run.err, run.curlCalls)
		}
	})
}

func TestMakefileOperatorSDKExternalOverride(t *testing.T) {
	t.Run("warns on version mismatch without downloading", func(t *testing.T) {
		c := newKindCheckout(t)
		ext := filepath.Join(t.TempDir(), "custom-sdk")
		writeFile(t, ext, "#!/bin/sh\necho 'operator-sdk version: \"v1.41.0\"'\n")
		if err := os.Chmod(ext, 0o755); err != nil {
			t.Fatal(err)
		}
		run := runMakeOperatorSDK(t, c, ext)
		if run.err != nil || len(run.curlCalls) != 0 || !strings.Contains(run.stdout, "does not report the pinned") {
			t.Fatalf("expected warning without download, got err=%v calls=%q out=%q", run.err, run.curlCalls, run.stdout)
		}
	})

	t.Run("fails when missing", func(t *testing.T) {
		c := newKindCheckout(t)
		ext := filepath.Join(t.TempDir(), "missing-sdk")
		run := runMakeOperatorSDK(t, c, ext)
		if run.err == nil || len(run.curlCalls) != 0 {
			t.Fatalf("expected error without download for missing external override, got err=%v calls=%q", run.err, run.curlCalls)
		}
	})
}
