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

var generatedPath = filepath.Join("..", "..", outputFile)

func TestGeneratedFileCurrent(t *testing.T) {
	consts, err := loadTxTypes()
	if err != nil {
		t.Fatal(err)
	}
	first, err := generate("tx", consts)
	if err != nil {
		t.Fatal(err)
	}
	second, err := generate("tx", consts)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("successive generator runs produced different source")
	}
	current, err := os.ReadFile(generatedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, current) {
		t.Fatalf("%s is stale; run go generate ./internal/tx", generatedPath)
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

	aliases := parseAliases(t, generatedPath)
	for _, c := range consts {
		if got := aliases[aliasName(c.Name)]; got != c.Name {
			t.Errorf("want alias %s = protocol.%s, got %q", aliasName(c.Name), c.Name, got)
		}
	}
	if len(aliases) != len(consts) {
		t.Errorf("%d aliases for %d protocol.TxType constants", len(aliases), len(consts))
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
