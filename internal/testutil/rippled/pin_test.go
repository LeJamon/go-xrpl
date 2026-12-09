package rippled

import (
	"encoding/json"
	"errors"
	"go/scanner"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const repositoryRoot = "../../.."

func TestPinFileRejectsMalformedLines(t *testing.T) {
	for name, data := range map[string]string{
		"quoted":    "ORACLE_TAG=\"1.2.3\"\n",
		"spaced":    "ORACLE_TAG = 1.2.3\n",
		"expansion": "ORACLE_IMAGE=oracle:$ORACLE_TAG\n",
		"no_value":  "ORACLE_TAG=\n",
		"no_key":    "=1.2.3\n",
		"bare_word": "ORACLE_TAG\n",
		"duplicate": "ORACLE_TAG=1.2.3\nORACLE_TAG=1.2.4\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parsePinFile(data); err == nil {
				t.Fatalf("accepted %q", data)
			}
		})
	}
	values, err := parsePinFile("# comment\n\nORACLE_TAG=1.2.3\n")
	if err != nil || len(values) != 1 || values["ORACLE_TAG"] != "1.2.3" {
		t.Fatalf("values=%v err=%v", values, err)
	}
}

func TestPinIsSelfConsistent(t *testing.T) {
	commit := regexp.MustCompile(`^[0-9a-f]{40}$`)
	digest := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for name, value := range map[string]string{
		"ORACLE_COMMIT":        Pin.Commit,
		"ORACLE_PUBLIC_COMMIT": Pin.PublicCommit,
		"ORACLE_PRIOR_COMMIT":  Pin.Prior.Commit,
	} {
		if !commit.MatchString(value) {
			t.Errorf("%s=%q is not a full lowercase commit", name, value)
		}
	}
	for name, value := range map[string]string{
		"ORACLE_PACKAGE_SHA256": Pin.PackageSHA256,
		"ORACLE_BINARY_SHA256":  Pin.BinarySHA256,
	} {
		if !digest.MatchString(value) {
			t.Errorf("%s=%q is not a lowercase SHA-256", name, value)
		}
	}
	// Recorded artefacts may lag the tag while a release bump is in progress.
	for name, value := range map[string]string{
		"ORACLE_CHECKOUT":    Pin.Checkout,
		"ORACLE_IMAGE":       Pin.Image,
		"ORACLE_PACKAGE_URL": Pin.PackageURL,
	} {
		if !strings.Contains(value, Pin.Tag) {
			t.Errorf("%s=%q does not name release %s", name, value, Pin.Tag)
		}
	}
	if !strings.Contains(Pin.Prior.Checkout, Pin.Prior.Tag) {
		t.Errorf("ORACLE_PRIOR_CHECKOUT=%q does not name release %s", Pin.Prior.Checkout, Pin.Prior.Tag)
	}
	if Pin.Prior.Tag == Pin.Tag || Pin.Prior.Commit == Pin.Commit || Pin.Prior.Commit == Pin.PublicCommit {
		t.Error("the prior release must differ from the target")
	}
	for _, path := range []string{Pin.Corpus, Pin.FinalOutcomes, Pin.AmendmentRegistry, PinPath} {
		if _, err := os.Stat(filepath.Join(repositoryRoot, filepath.FromSlash(path))); err != nil {
			t.Errorf("pinned artefact: %v", err)
		}
	}
}

// The Dockerfile cannot read the pin, so its literals are checked against it.
func TestOracleDockerfileMatchesPin(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repositoryRoot, "scripts/peer-interop/Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"ADD --checksum=sha256:" + Pin.PackageSHA256 + " " + Pin.PackageURL + " ",
		"'" + Pin.BinarySHA256 + "  /usr/bin/xrpld'",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("scripts/peer-interop/Dockerfile does not contain %q from %s", want, PinPath)
		}
	}
}

// pinnedIdentityAllowed lists the only tracked paths, besides the pin itself
// and prose (docs/, *.md), that may spell out the pinned commits or the names
// of the oracle checkout and recorded corpora. A trailing slash is a prefix.
// Every entry must exempt at least one line.
var pinnedIdentityAllowed = allowList{
	PinPath: "the pin",

	// Recorded from the oracle: provenance is part of the recording.
	Pin.Corpus + "/":                                             "recorded corpus",
	Pin.FinalOutcomes + "/":                                      "recorded outcomes",
	Pin.AmendmentRegistry:                                        "recorded amendment registry",
	"scripts/oracle/recorded/":                                   "archived recorder sources",
	"scripts/engine-coverage/inventory.json":                     "generated coverage inventory",
	"internal/rpc/testdata/server_definitions_final_hashes.json": "generated definitions fixture",

	// Recorder inputs compiled into, and checksummed with, each recording.
	"scripts/oracle/strict-corpus-config.json": "recorder config",
	"scripts/oracle/strict_recorder.cpp":       "recorder source",
}

// pinnedTagAllowed lists the code files that may still spell out the current
// or previous release tag, dotted (1.2.3) or compact (1_2_3, V123). Go files
// are only checked in string literals and identifiers, so comments that
// describe a release's behaviour are not restricted. Amendment names such as
// fixCleanup3_5_0 and pre-release tags are not release mentions. Every entry
// must exempt at least one line or file name.
var pinnedTagAllowed = allowList{
	"scripts/peer-interop/Dockerfile": "package URL, checked by TestOracleDockerfileMatchesPin",
	".github/workflows/ci.yml":        "job names and release branch triggers only (see workflowTagLine)",
	"internal/testing/enginefuzz/":    "frozen, fingerprinted fuzz amendment profile named after its release",
	"internal/tx/vault/testdata/":     "recorded vault fixture and its recorder",
	"scripts/oracle/recorded/":        "archived recorder sources",
}

var workflowTagLine = regexp.MustCompile(`^\s*(name|branches):`)

// allowList maps a tracked path, or a directory prefix ending in "/", to the
// reason it is exempt.
type allowList map[string]string

func (l allowList) entry(path string) (string, bool) {
	for entry := range l {
		if path == entry || strings.HasSuffix(entry, "/") && strings.HasPrefix(path, entry) {
			return entry, true
		}
	}
	return "", false
}

// reportUnused fails for entries that exempted nothing: a stale entry would
// silently exempt whatever is later added under its path.
func (l allowList) reportUnused(t *testing.T, name string, used map[string]bool) {
	t.Helper()
	for entry, reason := range l {
		if !used[entry] {
			t.Errorf("%s entry %q (%s) exempts nothing; remove it", name, entry, reason)
		}
	}
}

func isProse(path string) bool {
	return strings.HasPrefix(path, "docs/") || strings.HasSuffix(path, ".md")
}

// gitGrep returns "path:line:text" for every tracked text line matching one of
// the extended regular expressions.
func gitGrep(t *testing.T, patterns []string, pathspecs ...string) []string {
	t.Helper()
	args := []string{"-C", repositoryRoot, "grep", "--full-name", "-n", "-I", "-E"}
	for _, pattern := range patterns {
		args = append(args, "-e", pattern)
	}
	if len(pathspecs) == 0 {
		pathspecs = []string{":/"}
	}
	args = append(append(args, "--"), pathspecs...)
	out, err := exec.CommandContext(t.Context(), "git", args...).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil
	}
	if err != nil {
		t.Fatalf("git grep: %v", err)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
}

func TestPinnedIdentityIsNotDuplicated(t *testing.T) {
	identity := []string{
		Pin.Commit, Pin.PublicCommit,
		filepath.Base(Pin.Checkout), filepath.Base(Pin.Corpus), filepath.Base(Pin.FinalOutcomes),
	}
	for i, value := range identity {
		identity[i] = regexp.QuoteMeta(value)
	}
	used := make(map[string]bool)
	for _, hit := range gitGrep(t, identity) {
		path, _, _ := strings.Cut(hit, ":")
		if isProse(path) {
			continue
		}
		if entry, ok := pinnedIdentityAllowed.entry(path); ok {
			used[entry] = true
			continue
		}
		t.Errorf("%s\n\tread it from %s (rippled.Pin in Go) instead of hard-coding it", hit, PinPath)
	}
	pinnedIdentityAllowed.reportUnused(t, "pinnedIdentityAllowed", used)
}

func TestReleaseTagIsNotHardCoded(t *testing.T) {
	tags, amendments := []string{Pin.Tag, Pin.Prior.Tag}, pinnedAmendmentNames(t)
	release := newReleaseMatcher(tags, amendments, true)
	// Recorded artefacts are named after their dotted release by design.
	compact := newReleaseMatcher(tags, amendments, false)
	used := make(map[string]bool)
	violation := func(path, hit string) {
		t.Helper()
		if entry, ok := pinnedTagAllowed.entry(path); ok {
			used[entry] = true
			return
		}
		t.Errorf("%s\n\tread the release from %s (rippled.Pin in Go) or use a version-neutral name", hit, PinPath)
	}

	files, err := exec.CommandContext(t.Context(), "git", "-C", repositoryRoot, "ls-files", "--full-name", ":/").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	for _, path := range strings.Split(strings.TrimSuffix(string(files), "\n"), "\n") {
		if compact.matches(path) {
			violation(path, path+": file name")
		}
	}

	code := []string{":/*.go", ":/*.sh", ":/*.py", ":/*.yml", ":/*.yaml", ":/justfile", ":/*Dockerfile"}
	goTokens := make(map[string]map[string]bool)
	for _, hit := range gitGrep(t, release.spellings, code...) {
		path, rest, _ := strings.Cut(hit, ":")
		line, text, _ := strings.Cut(rest, ":")
		if !release.matches(text) {
			continue
		}
		if strings.HasSuffix(path, ".go") {
			if goTokens[path] == nil {
				goTokens[path] = tokenLines(t, path, release.matches)
			}
			if !goTokens[path][line] {
				continue
			}
		}
		if strings.HasPrefix(path, ".github/workflows/") && !workflowTagLine.MatchString(text) {
			t.Errorf("%s\n\tonly job names and branch triggers may name the release; load %s with ./.github/actions/oracle-pin", hit, PinPath)
			continue
		}
		violation(path, hit)
	}
	pinnedTagAllowed.reportUnused(t, "pinnedTagAllowed", used)
}

func TestReleaseMatcher(t *testing.T) {
	tags, amendments := []string{"9.8.7", "9.8.6"}, []string{"Cleanup9_8_7", "AMMv1_3"}
	release := newReleaseMatcher(tags, amendments, true)
	compact := newReleaseMatcher(tags, amendments, false)
	for file, want := range map[string]bool{
		"release-9.8.7.json":     false,
		"release_V987.json":      true,
		"release_9_8_7-rc1.json": false,
	} {
		if got := compact.matches(file); got != want {
			t.Errorf("compact.matches(%q) = %v, want %v", file, got, want)
		}
	}
	for text, want := range map[string]bool{
		`"9.8.7"`:                      true,
		`"go-v9.8.6-supported"`:        true,
		"generate_private9_8_6.py":     true,
		"privateV986Registry":          true,
		"19.8.7":                       false,
		"9.8.70":                       false,
		"9_8_70_registry":              false,
		"V9870":                        false,
		"Test2V987":                    true,
		"profilev987":                  true,
		"v9_8_7":                       true,
		`"9.8.7-rc1"`:                  false,
		`"9_8_7-beta2"`:                false,
		`"V987-b1"`:                    false,
		`"9.8.7-rc1,9.8.7-rc2"`:        false,
		`"9.8.7-rc1 and 9.8.7"`:        true,
		`"9.8.7,9.8.7-rc2"`:            true,
		"FeatureFixCleanup9_8_7":       false,
		"FeatureFixCleanup9_8_7 9.8.7": true,
		"fixcleanup9_8_7_off":          false,
		"9.8.5":                        false,
		"987":                          false,
	} {
		if got := release.matches(text); got != want {
			t.Errorf("matches(%q) = %v, want %v", text, got, want)
		}
	}
}

// releaseMatcher finds exact numeric-component spellings of release tags.
type releaseMatcher struct {
	spellings []string
	spelled   *regexp.Regexp
	ignored   *regexp.Regexp
}

// newReleaseMatcher matches compact spellings, and dotted ones if requested.
// It ignores pre-release tags and the amendment names, such as Cleanup1_2_3,
// that contain a spelling.
func newReleaseMatcher(tags, amendments []string, dotted bool) releaseMatcher {
	var spellings []string
	for _, tag := range tags {
		parts := strings.Split(tag, ".")
		spellings = append(spellings, strings.Join(parts, "_"), "[Vv]"+strings.Join(parts, ""))
		if dotted {
			spellings = append(spellings, regexp.QuoteMeta(tag))
		}
	}
	bounded := make([]string, 0, len(spellings))
	for _, spelling := range spellings {
		if !strings.HasPrefix(spelling, "[Vv]") {
			spelling = `(^|[^0-9])` + spelling
		}
		bounded = append(bounded, spelling+`([^0-9]|$)`)
	}
	spelled := regexp.MustCompile(strings.Join(bounded, "|"))
	ignored := []string{`(` + strings.Join(spellings, "|") + `)-(rc|beta|alpha|b)[0-9]+(\.[0-9]+)*`}
	for _, name := range amendments {
		if spelled.MatchString(name) {
			ignored = append(ignored, "(?i:"+regexp.QuoteMeta(name)+")")
		}
	}
	return releaseMatcher{
		spellings: spellings,
		spelled:   spelled,
		ignored:   regexp.MustCompile(strings.Join(ignored, "|")),
	}
}

func (m releaseMatcher) matches(text string) bool {
	return m.spelled.MatchString(m.ignored.ReplaceAllString(text, " "))
}

// pinnedAmendmentNames returns the amendment source names (Cleanup3_5_0 for
// fixCleanup3_5_0) recorded in the pinned registry.
func pinnedAmendmentNames(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repositoryRoot, filepath.FromSlash(Pin.AmendmentRegistry)))
	if err != nil {
		t.Fatal(err)
	}
	var registry struct {
		Registrations []struct {
			SourceName string `json:"source_name"`
		} `json:"registrations"`
	}
	if err := json.Unmarshal(data, &registry); err != nil {
		t.Fatalf("%s: %v", Pin.AmendmentRegistry, err)
	}
	names := make([]string, 0, len(registry.Registrations))
	for _, registration := range registry.Registrations {
		names = append(names, registration.SourceName)
	}
	return names
}

// tokenLines returns the lines of a Go file holding a string literal or
// identifier for which match is true.
func tokenLines(t *testing.T, path string, match func(string) bool) map[string]bool {
	t.Helper()
	source, err := os.ReadFile(filepath.Join(repositoryRoot, filepath.FromSlash(path)))
	if err != nil {
		t.Fatal(err)
	}
	files := token.NewFileSet()
	var lexer scanner.Scanner
	lexer.Init(files.AddFile(path, files.Base(), len(source)), source, nil, 0)
	lines := make(map[string]bool)
	for {
		position, kind, literal := lexer.Scan()
		if kind == token.EOF {
			return lines
		}
		if kind != token.STRING && kind != token.IDENT || !match(literal) {
			continue
		}
		// A raw string may span lines; mark each one that carries a match.
		first := files.Position(position).Line
		for offset, text := range strings.Split(literal, "\n") {
			if match(text) {
				lines[strconv.Itoa(first+offset)] = true
			}
		}
	}
}
