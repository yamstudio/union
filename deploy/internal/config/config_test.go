package config

import (
	"os"
	"path/filepath"
	"testing"
)

func good() map[string]string {
	return map[string]string{
		"tenant": "00000000-0000-0000-0000-000000000000", "audience-uri": "api://unicorn", "audience-id": "00000000-0000-0000-0000-0000000000aa",
		"images-url": "https://store.example.net/images", "domain": "example.com",
		"identity-client-id": "00000000-0000-0000-0000-000000000000", "identity-credential": "/etc/union/identity.pem",
	}
}

func TestParseDerivesIssuerAndKeys(t *testing.T) {
	c, err := Parse(good())
	if err != nil {
		t.Fatal(err)
	}
	if c.Issuer != "https://login.microsoftonline.com/00000000-0000-0000-0000-000000000000/v2.0" || c.JWKSURL != "https://login.microsoftonline.com/00000000-0000-0000-0000-000000000000/discovery/v2.0/keys" || c.TokenURL != "https://login.microsoftonline.com/00000000-0000-0000-0000-000000000000/oauth2/v2.0/token" || c.Listen != "127.0.0.1:8480" || len(c.Audiences) != 2 {
		t.Fatalf("%+v", c)
	}
}

func TestParseRefusesWeakeningValues(t *testing.T) {
	for name, mut := range map[string]func(map[string]string){
		"no tenant":         func(m map[string]string) { delete(m, "tenant") },
		"bad tenant":        func(m map[string]string) { m["tenant"] = "common" },
		"http images":       func(m map[string]string) { m["images-url"] = "http://store.example.net/images" },
		"trailing slash":    func(m map[string]string) { m["images-url"] = "https://store.example.net/images/" },
		"images with query": func(m map[string]string) { m["images-url"] = "https://store.example.net/images?sas=1" },
		"http login":        func(m map[string]string) { m["login-url"] = "http://login.example.com" },
		"bad audience":      func(m map[string]string) { m["audience-uri"] = "union" },
		"bad domain":        func(m map[string]string) { m["domain"] = "a/b" },
		"public listen":     func(m map[string]string) { m["listen"] = "0.0.0.0:8480" },
		"no identity":       func(m map[string]string) { delete(m, "identity-client-id") },
		"bad identity":      func(m map[string]string) { m["identity-client-id"] = "host" },
		"no credential":     func(m map[string]string) { delete(m, "identity-credential") },
		"credential path":   func(m map[string]string) { m["identity-credential"] = "identity.pem" },
		"another endpoint":  func(m map[string]string) { m["identity-endpoint"] = "http://127.0.0.1:8481/token" },
		"unknown key":       func(m map[string]string) { m["skip-checks"] = "1" },
		"http backups":      func(m map[string]string) { m["backups-url"] = "http://store.example.net/backups" },
		"backups slash":     func(m map[string]string) { m["backups-url"] = "https://store.example.net/backups/" },
	} {
		m := good()
		mut(m)
		if _, err := Parse(m); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoadRejectsMalformedAndDuplicate(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) string {
		p := filepath.Join(dir, "c")
		os.WriteFile(p, []byte(s), 0o600)
		return p
	}
	valid := "tenant=00000000-0000-0000-0000-000000000000\naudience-uri=api://x\naudience-id=00000000-0000-0000-0000-0000000000aa\nimages-url=https://s.example.net/i\ndomain=example.com\nidentity-client-id=00000000-0000-0000-0000-000000000000\nidentity-credential=/etc/union/identity.pem\n"
	// Each of these would be accepted but for the one line under test, so the refusal is for that line alone.
	for name, extra := range map[string]string{
		"duplicate key":        "domain=example.org\n",
		"line without equals":  "garbage\n",
		"empty key":            "=x\n",
		"unknown key":          "skip=1\n",
		"login url with slash": "login-url=https://login.example.com/\n",
	} {
		if _, err := Load(write(valid + extra)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := Load(write(valid)); err != nil {
		t.Errorf("the base file must be valid: %v", err)
	}
	if _, err := Load(filepath.Join(dir, "missing")); err == nil {
		t.Error("missing file accepted")
	}
	if _, err := Load(write("# c\n\n" + valid)); err != nil {
		t.Error(err)
	}
}

func TestBackupsURLIsOptional(t *testing.T) {
	c, err := Parse(good())
	if err != nil || c.BackupsURL != "" {
		t.Fatalf("%+v %v", c, err)
	}
	m := good()
	m["backups-url"] = "https://store.example.net/backups"
	if c, err = Parse(m); err != nil || c.BackupsURL != "https://store.example.net/backups" {
		t.Fatalf("%+v %v", c, err)
	}
}
