package hack

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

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

// makeKindRun is one `make kind` in the repository root.
type makeKindRun struct {
	stdout, stderr string
	err            error
	curlCalls      []string
}

// runMakeKind runs `make kind` against the real Makefile with KIND and LOCALBIN
// set on the command line, and a curl stand-in first on PATH that records each
// call and, unless failDownload is set, writes a kind reporting kindPinLine to
// its -o path without the execute bit - so an executable result shows the
// recipe's own chmod ran. failDownload makes it fail as curl -f does on a 404,
// writing nothing.
func runMakeKind(t *testing.T, localbin, kind string, failDownload bool) makeKindRun {
	t.Helper()

	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolving repository root: %v", err)
	}
	stubs := t.TempDir()
	curlLog := filepath.Join(stubs, "curl.log")
	writeFile(t, filepath.Join(stubs, "curl"), `#!/bin/sh
printf '%s\n' "$*" >> "$CURL_STUB_LOG"
if [ -n "$CURL_STUB_FAIL" ]; then
	echo "curl: (22) The requested URL returned error: 404" >&2
	exit 22
fi
out=
while [ $# -gt 0 ]; do
	case "$1" in
	(-*o) out="$2"; shift 2 ;;
	(*) shift ;;
	esac
done
printf '#!/bin/sh\necho "%s"\n' "$CURL_STUB_KIND_LINE" > "$out"
`)
	if err := os.Chmod(filepath.Join(stubs, "curl"), 0o755); err != nil {
		t.Fatalf("chmod curl stand-in: %v", err)
	}

	fail := ""
	if failDownload {
		fail = "1"
	}
	cmd := exec.Command("make", "--no-print-directory", "-C", root, "kind",
		"LOCALBIN="+localbin, "KIND="+kind, "KIND_VERSION="+kindPin)
	// A later PATH entry in Env wins over the inherited one.
	cmd.Env = append(childMakeEnv(),
		"PATH="+stubs+string(os.PathListSeparator)+os.Getenv("PATH"),
		"CURL_STUB_LOG="+curlLog,
		"CURL_STUB_FAIL="+fail,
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
		run.curlCalls = strings.Split(strings.TrimSpace(string(body)), "\n")
	} else if !os.IsNotExist(err) {
		t.Fatalf("reading curl log: %v", err)
	}
	return run
}

// childMakeEnv is this process's environment without an enclosing make's
// flags. Under `make test`, MAKEFLAGS carries that make's options to every
// make below it: `make -i test` would have the child ignore the failures these
// tests expect, and `make -n test` would have it run nothing.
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

// kindDirs returns a LOCALBIN that does not exist yet and an existing
// directory outside it, both with a space in their path, as a checkout under
// macOS ~/Library/Application Support has.
func kindDirs(t *testing.T) (localbin, outside string) {
	t.Helper()
	dir := t.TempDir()
	outside = filepath.Join(dir, "own kind")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", outside, err)
	}
	return filepath.Join(dir, "local bin"), outside
}

// TestMakeKindUsesAnOverrideOutsideBinAsSupplied is the regression test for
// make kind downloading the pinned kind over a KIND the developer pointed at
// their own binary outside bin/. Such a path is used as supplied: a note when
// it reports another version, silence at the pin, and never a download.
func TestMakeKindUsesAnOverrideOutsideBinAsSupplied(t *testing.T) {
	for _, tc := range []struct {
		name, versionLine string
		wantNote          bool
	}{
		{name: "older version", versionLine: kindOlderLine, wantNote: true},
		{name: "pinned version", versionLine: kindPinLine, wantNote: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localbin, outside := kindDirs(t)
			kind := filepath.Join(outside, "kind")
			writeKind(t, kind, tc.versionLine, 0o755)
			before := readFile(t, kind)

			run := runMakeKind(t, localbin, kind, false)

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
			if got := readFile(t, kind); got != before {
				t.Errorf("the supplied kind was rewritten:\n%s", got)
			}
			if len(run.curlCalls) != 0 {
				t.Errorf("curl was called for a supplied kind: %q", run.curlCalls)
			}
			if _, err := os.Stat(filepath.Join(localbin, "kind")); !os.IsNotExist(err) {
				t.Errorf("make kind created a kind in LOCALBIN (stat error %v)", err)
			}
		})
	}
}

// TestMakeKindRejectsAnOverrideOutsideBinThatIsNotExecutable covers the error
// half of the same rule: a KIND outside bin/ that is missing or not executable
// fails make kind with a message naming the path, instead of being downloaded
// into.
func TestMakeKindRejectsAnOverrideOutsideBinThatIsNotExecutable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		create bool
	}{
		{name: "missing file", create: false},
		{name: "file without the execute bit", create: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localbin, outside := kindDirs(t)
			kind := filepath.Join(outside, "kind")
			if tc.create {
				writeKind(t, kind, kindOlderLine, 0o644)
			}

			run := runMakeKind(t, localbin, kind, false)

			if run.err == nil {
				t.Fatalf("make kind succeeded, want a failure\nstdout:\n%s", run.stdout)
			}
			if want := kind + " is outside " + localbin + " and is not an executable file"; !strings.Contains(run.stderr, want) {
				t.Errorf("stderr = %q, want it to contain %q", run.stderr, want)
			}
			if len(run.curlCalls) != 0 {
				t.Errorf("curl was called for a supplied kind: %q", run.curlCalls)
			}
			info, err := os.Stat(kind)
			switch {
			case !tc.create && !os.IsNotExist(err):
				t.Errorf("make kind created the missing override (stat error %v)", err)
			case tc.create && err != nil:
				t.Errorf("the supplied kind is gone: %v", err)
			case tc.create && info.Mode().Perm() != 0o644:
				t.Errorf("the supplied kind's mode changed to %v", info.Mode().Perm())
			}
		})
	}
}

// TestMakeKindInstallsThePinInsideBin keeps the default path working: a kind
// in bin/ that is missing or reports another version is downloaded at the pin,
// as docs/development.md promises for every install target.
func TestMakeKindInstallsThePinInsideBin(t *testing.T) {
	for _, tc := range []struct {
		name         string
		existingLine string
	}{
		{name: "missing kind", existingLine: ""},
		{name: "older kind", existingLine: kindOlderLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localbin, _ := kindDirs(t)
			kind := filepath.Join(localbin, "kind")
			if tc.existingLine != "" {
				writeKind(t, kind, tc.existingLine, 0o755)
			}

			run := runMakeKind(t, localbin, kind, false)

			if run.err != nil {
				t.Fatalf("make kind failed: %v\nstdout:\n%s\nstderr:\n%s", run.err, run.stdout, run.stderr)
			}
			if len(run.curlCalls) != 1 || !strings.Contains(run.curlCalls[0], kind+" "+kindDownloadPrefix) {
				t.Errorf("curl calls = %q, want one download of %s* to %s", run.curlCalls, kindDownloadPrefix, kind)
			}
			out, err := exec.Command(kind, "version").Output()
			if err != nil {
				t.Fatalf("running the installed kind: %v", err)
			}
			if got := strings.TrimSpace(string(out)); got != kindPinLine {
				t.Errorf("installed kind reports %q, want %q", got, kindPinLine)
			}
		})
	}
}

// TestMakeKindFailsWhenTheDownloadFails covers a failed download over an older
// kind in bin/: make kind must fail rather than exit 0 with the older kind
// still in place.
func TestMakeKindFailsWhenTheDownloadFails(t *testing.T) {
	localbin, _ := kindDirs(t)
	kind := filepath.Join(localbin, "kind")
	writeKind(t, kind, kindOlderLine, 0o755)

	run := runMakeKind(t, localbin, kind, true)

	if run.err == nil {
		t.Fatalf("make kind succeeded after a failed download\nstdout:\n%s", run.stdout)
	}
	if len(run.curlCalls) != 1 {
		t.Errorf("curl calls = %q, want one download attempt", run.curlCalls)
	}
}
