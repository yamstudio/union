package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"yamstudio.unicorn/deploy/internal/signer"
)

func keyCmd(t *testing.T, dir, cmd string) (list struct{ Keys []map[string]string }, info string, err error) {
	t.Helper()
	var out, inf bytes.Buffer
	err = keyCommand(cmd, []string{"-key-dir", dir}, &out, &inf)
	if err == nil {
		if jerr := json.Unmarshal(out.Bytes(), &list); jerr != nil {
			t.Fatalf("%s printed something that is not a key list: %v\n%s", cmd, jerr, out.String())
		}
	}
	return list, inf.String(), err
}

func TestKeyLifecycle(t *testing.T) {
	dir := t.TempDir()
	cur := filepath.Join(dir, signer.CurrentKey)

	if _, _, err := keyCmd(t, dir, "jwks"); err == nil {
		t.Fatal("jwks with no key succeeded")
	}
	list, info, err := keyCmd(t, dir, "init")
	if err != nil || len(list.Keys) != 1 || !strings.Contains(info, "key created") {
		t.Fatalf("init: %v %v %q", list, err, info)
	}
	first := list.Keys[0]["kid"]
	before, _ := os.ReadFile(cur)

	// Running init again changes nothing and prints the same list.
	list, info, err = keyCmd(t, dir, "init")
	if err != nil || list.Keys[0]["kid"] != first || !strings.Contains(info, "already exists") {
		t.Fatalf("second init: %v %v %q", list, err, info)
	}
	if after, _ := os.ReadFile(cur); !bytes.Equal(before, after) {
		t.Fatal("the key changed")
	}

	// Staging lists both keys, current first; a second staging is refused.
	list, _, err = keyCmd(t, dir, "stage")
	if err != nil || len(list.Keys) != 2 || list.Keys[0]["kid"] != first {
		t.Fatalf("stage: %v %v", list, err)
	}
	next := list.Keys[1]["kid"]
	if _, _, err := keyCmd(t, dir, "stage"); err == nil {
		t.Fatal("staged twice")
	}
	if l, _, err := keyCmd(t, dir, "jwks"); err != nil || len(l.Keys) != 2 {
		t.Fatalf("jwks while staged: %v %v", l, err)
	}

	// Promotion leaves only the new key.
	list, _, err = keyCmd(t, dir, "promote")
	if err != nil || len(list.Keys) != 1 || list.Keys[0]["kid"] != next {
		t.Fatalf("promote: %v %v", list, err)
	}
	if _, _, err := keyCmd(t, dir, "promote"); err == nil {
		t.Fatal("promoted with nothing staged")
	}
}

func TestNothingPrivateIsPrinted(t *testing.T) {
	dir := t.TempDir()
	var out, inf bytes.Buffer
	if err := keyCommand("init", []string{"-key-dir", dir}, &out, &inf); err != nil {
		t.Fatal(err)
	}
	priv, _ := os.ReadFile(filepath.Join(dir, signer.CurrentKey))
	body := strings.Split(string(priv), "\n")[1] // a line of the key's own encoding
	for _, s := range []string{out.String(), inf.String()} {
		if strings.Contains(s, "PRIVATE") || strings.Contains(s, body) {
			t.Fatal("private key material reached the output")
		}
	}
}
