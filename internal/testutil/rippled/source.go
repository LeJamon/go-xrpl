// Package rippled locates pinned protocol source files for inventory tests.
package rippled

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

var sourceHashes = map[string]string{
	"include/xrpl/protocol/SField.h":                    "7c5847e88df4f890aed5880a4b02efdb9619f8ee55f916f765b416f253a6042f",
	"include/xrpl/protocol/detail/sfields.macro":        "c7567717e4391d7d937110f927a4444649953e9cd3bccf7f4cebd3348fe41953",
	"include/xrpl/protocol/detail/transactions.macro":   "e20a6706c79a7e310cc07e8ea8e17b78ed06f6ca8cb6e2f17894d36566ec557b",
	"include/xrpl/protocol/detail/ledger_entries.macro": "2ad6205522d240784dd486d8a0147a396df91d079e660b98a07b0a7e3950e5c8",
	"include/xrpl/protocol/TER.h":                       "ba315856555ddec5c1b42d623af3c4b6ac18ac168fd446fec5142f2a074e1879",
	"include/xrpl/protocol/LedgerFormats.h":             "7caad8a1d9906aa4ca39e0430ab19c4ff5745f557d9a37252c2efb70431429bf",
	"src/libxrpl/protocol/LedgerFormats.cpp":            "6775a368d73f659e81ddef30b742489d7f7bcac96089296e747aaab34b983b28",
	"src/libxrpl/protocol/TxFormats.cpp":                "fc9eff792853e07214933d6bf0ca6a9a4bf8402e22f682e2636eb78b71112afb",
}

// File returns an inventory input verified against the pinned rippled release.
// GOXRPL_ORACLE_DIR selects a public or private checkout of that release.
func File(t testing.TB, relative string) string {
	t.Helper()
	if _, ok := sourceHashes[relative]; !ok {
		t.Fatalf("no pinned rippled %s source hash for %q", Pin.Tag, relative)
	}
	root := os.Getenv("GOXRPL_ORACLE_DIR")
	if root == "" {
		_, caller, _, ok := runtime.Caller(0)
		if !ok {
			t.Fatal("resolve oracle helper source path")
		}
		root = findCheckout(filepath.Dir(caller), Pin.Checkout)
	}
	if root == "" {
		t.Fatalf("rippled %s oracle not found; set GOXRPL_ORACLE_DIR to a clean %s checkout at tag %[1]s", Pin.Tag, Pin.PublicRepository)
	}
	path, err := verifiedFile(t.Context(), root, relative, Pin.Commit, Pin.PublicCommit)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: source bytes match pinned %s SHA-256 %s", relative, Pin.Tag, sourceHashes[relative])
	return path
}

func findCheckout(start, relative string) string {
	for dir := start; ; dir = filepath.Dir(dir) {
		candidate := filepath.Join(dir, filepath.FromSlash(relative))
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			return candidate
		}
		if parent := filepath.Dir(dir); parent == dir {
			return ""
		}
	}
}

func verifiedFile(ctx context.Context, root, relative string, wantCommits ...string) (string, error) {
	wantHash, ok := sourceHashes[relative]
	if !ok {
		return "", fmt.Errorf("unrecorded oracle source file %q", relative)
	}
	for _, check := range []struct {
		args []string
		want []string
	}{
		{[]string{"rev-parse", "HEAD"}, wantCommits},
		{[]string{"status", "--porcelain=v1", "--untracked-files=all"}, []string{""}},
	} {
		args := append([]string{"-C", root}, check.args...)
		// #nosec G702 -- git is fixed; the trusted checkout path is one argument, never shell code.
		out, err := exec.CommandContext(ctx, "git", args...).CombinedOutput()
		if err != nil || !slices.Contains(check.want, strings.TrimSpace(string(out))) {
			return "", fmt.Errorf("oracle %s: git %v: got %q, want one of %q (error: %v)", root, check.args, strings.TrimSpace(string(out)), check.want, err)
		}
	}
	path := filepath.Join(root, filepath.FromSlash(relative))
	dir, err := os.OpenRoot(root)
	if err != nil {
		return "", fmt.Errorf("open oracle checkout: %w", err)
	}
	defer dir.Close()
	file, err := dir.Open(filepath.FromSlash(relative))
	if err != nil {
		return "", fmt.Errorf("open oracle source: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		return "", fmt.Errorf("read oracle source: %w", err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(data)); got != wantHash {
		return "", fmt.Errorf("oracle %s SHA-256 = %s, want pinned %s %s", relative, got, Pin.Tag, wantHash)
	}
	return path, nil
}
