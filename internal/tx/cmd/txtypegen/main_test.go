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
	current, err := os.ReadFile(generatedPath)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		consts, err := loadTxTypes(protocolPath)
		if err != nil {
			t.Fatal(err)
		}
		src, err := generate("tx", consts)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(src, current) {
			t.Fatalf("%s is stale; run go generate ./internal/tx", generatedPath)
		}
	}
}

func TestSameLineDeclarationOrder(t *testing.T) {
	consts, err := loadTxTypes("./testdata/order")
	if err != nil {
		t.Fatal(err)
	}
	if len(consts) != 2 || consts[0].Name != "TxTypeZ" || consts[1].Name != "TxTypeA" {
		t.Fatalf("want TxTypeZ followed by TxTypeA, got %v", consts)
	}
}

func TestEveryTxTypeAliased(t *testing.T) {
	consts, err := loadTxTypes(protocolPath)
	if err != nil {
		t.Fatal(err)
	}
	byValue := make(map[uint64]int, len(consts))
	for _, c := range consts {
		byValue[c.Value]++
	}
	for code := range uint64(1 << 16) {
		name := protocol.TxType(code).String()
		if !strings.HasPrefix(name, "Unknown(") && byValue[code] != 1 {
			t.Errorf("transaction type %s (%d) has %d protocol.TxType constants, want 1", name, code, byValue[code])
		}
	}

	aliases := parseAliases(t, generatedPath)
	for _, c := range consts {
		want := strings.TrimPrefix(c.Name, "Tx")
		if got := aliases[want]; got != c.Name {
			t.Errorf("want alias %s = protocol.%s, got %q", want, c.Name, got)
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
			if len(vs.Values) != len(vs.Names) {
				t.Fatalf("%s: expected an explicit value for each generated alias", path)
			}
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
