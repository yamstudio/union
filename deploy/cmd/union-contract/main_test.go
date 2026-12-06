package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadEnvFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "e")
	os.WriteFile(p, []byte("# comment\n\nAPP_A=1\nDOTNET_gcConcurrent=0\nAPP_URL=https://x/?a=b\n"), 0o600)
	env, err := readEnvFile(p)
	if err != nil || len(env) != 3 || env["APP_URL"] != "https://x/?a=b" || env["DOTNET_gcConcurrent"] != "0" {
		t.Fatalf("%v %v", env, err)
	}
	os.WriteFile(p, []byte("nonsense\n"), 0o600)
	if _, err := readEnvFile(p); err == nil {
		t.Fatal("a line without = accepted")
	}
	if env, err := readEnvFile(""); err != nil || len(env) != 0 {
		t.Fatal("no file must mean no env")
	}
}
