package main

import (
	"bytes"
	"os"
	"testing"
)

func TestGeneratedVersions(t *testing.T) {
	generated, err := os.ReadFile("../../xrpl.pb.go")
	if err != nil {
		t.Fatal(err)
	}
	header, _, _ := bytes.Cut(generated, []byte("package proto"))
	header = bytes.ReplaceAll(header, []byte("\r\n"), []byte("\n"))
	for _, marker := range []string{
		"protoc-gen-go " + protocGenGoVersion,
		"protoc        v7." + protocVersion,
	} {
		if !bytes.Contains(header, []byte(marker+"\n")) {
			t.Errorf("xrpl.pb.go does not contain %q", marker)
		}
	}
}
