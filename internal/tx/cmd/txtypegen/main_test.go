package main

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/protocol"
)

var targets = []struct{ pkg, dir string }{
	{"tx", filepath.Join("..", "..")},
	{"invariants", filepath.Join("..", "..", "invariants")},
}

func TestGeneratedFilesCurrent(t *testing.T) {
	consts, err := loadTxTypes()
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range targets {
		t.Run(target.pkg, func(t *testing.T) {
			first, err := generate(target.pkg, consts)
			if err != nil {
				t.Fatal(err)
			}
			second, err := generate(target.pkg, consts)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(first, second) {
				t.Fatal("successive generator runs produced different source")
			}
			path := filepath.Join(target.dir, outputFile)
			current, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(first, current) {
				t.Fatalf("%s is stale; run go generate ./internal/tx ./internal/tx/invariants", path)
			}
		})
	}
}

func TestEveryTxTypeAliased(t *testing.T) {
	consts, err := loadTxTypes()
	if err != nil {
		t.Fatal(err)
	}
	byValue := make(map[uint64]bool, len(consts))
	for _, c := range consts {
		byValue[c.Value] = true
	}
	for code := range uint64(1 << 16) {
		name := protocol.TxType(code).String()
		if !strings.HasPrefix(name, "Unknown(") && !byValue[code] {
			t.Errorf("transaction type %s (%d) has no protocol.TxType constant", name, code)
		}
	}

	for _, target := range targets {
		t.Run(target.pkg, func(t *testing.T) {
			aliases := parseAliases(t, filepath.Join(target.dir, outputFile))
			for _, c := range consts {
				if got := aliases[aliasName(c.Name)]; got != c.Name {
					t.Errorf("%s: want alias %s = protocol.%s, got %q", target.pkg, aliasName(c.Name), c.Name, got)
				}
			}
			if len(aliases) != len(consts) {
				t.Errorf("%s: %d aliases for %d protocol.TxType constants", target.pkg, len(aliases), len(consts))
			}
		})
	}
}

// parseAliases maps each `TypeX = protocol.Y` constant in path to Y.
func parseAliases(t *testing.T, path string) map[string]string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	aliases := make(map[string]string)
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, name := range vs.Names {
				if sel, ok := vs.Values[i].(*ast.SelectorExpr); ok {
					if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "protocol" {
						aliases[name.Name] = sel.Sel.Name
					}
				}
			}
		}
	}
	return aliases
}
