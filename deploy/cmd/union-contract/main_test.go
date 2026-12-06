package main

import (
	"context"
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

func TestRemoveTakesAnonymousVolumesWithIt(t *testing.T) {
	dir := t.TempDir()
	calls, fake := filepath.Join(dir, "calls"), filepath.Join(dir, "podman")
	os.WriteFile(fake, []byte("#!/bin/sh\necho \"$@\" >> "+calls+"\n"), 0o700)
	runner{ctx: context.Background(), pod: fake}.remove([]string{"a", "b"})
	got, err := os.ReadFile(calls)
	if want := "rm --force --volumes --time 2 a\nrm --force --volumes --time 2 b\n"; err != nil || string(got) != want {
		t.Fatalf("%q %v", got, err)
	}
}
