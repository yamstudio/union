package signer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEncodeThenDecodeRoundTripsSortedByLabel(t *testing.T) {
	in := []App{{"zeta", testOID2}, {"alpha", testOID}}
	b, err := Encode(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 || out[0].Label != "alpha" || out[1].Label != "zeta" || out[0].OID != testOID {
		t.Fatalf("got %v", out)
	}
	if b, err := Encode(nil); err != nil || !strings.Contains(string(b), `"apps": []`) {
		t.Fatalf("an empty list must say so, not null: %s %v", b, err)
	}
}

func TestTheListRefusesAnythingMalformed(t *testing.T) {
	good := `{"version":1,"apps":[{"label":"alpha","oid":"` + testOID + `"}]}`
	if _, err := Decode([]byte(good)); err != nil {
		t.Fatal(err)
	}
	many := make([]App, MaxApps+1)
	for i := range many {
		many[i] = App{Label: "app" + strings.Repeat("a", i%5) + string(rune('a'+i/26%26)) + string(rune('a'+i%26)), OID: testOID}
	}
	if _, err := Encode(many); err == nil {
		t.Error("an oversized list was encoded")
	}
	for name, doc := range map[string]string{
		"unknown field":  `{"version":1,"apps":[],"extra":1}`,
		"unknown entry":  `{"version":1,"apps":[{"label":"alpha","oid":"` + testOID + `","uid":0}]}`,
		"wrong version":  `{"version":2,"apps":[]}`,
		"no version":     `{"apps":[]}`,
		"trailing data":  good + good,
		"not json":       `apps`,
		"bad label":      `{"version":1,"apps":[{"label":"Alpha","oid":"` + testOID + `"}]}`,
		"reserved label": `{"version":1,"apps":[{"label":"postgres","oid":"` + testOID + `"}]}`,
		"path as label":  `{"version":1,"apps":[{"label":"../etc","oid":"` + testOID + `"}]}`,
		"upper-case oid": `{"version":1,"apps":[{"label":"alpha","oid":"` + strings.ToUpper(testOIDHex) + `"}]}`,
		"short oid":      `{"version":1,"apps":[{"label":"alpha","oid":"1234"}]}`,
		"repeated label": `{"version":1,"apps":[{"label":"alpha","oid":"` + testOID + `"},{"label":"alpha","oid":"` + testOID2 + `"}]}`,
		"repeated oid":   `{"version":1,"apps":[{"label":"alpha","oid":"` + testOID + `"},{"label":"beta","oid":"` + testOID + `"}]}`,
	} {
		if _, err := Decode([]byte(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestWriteListThenReadListChecksWhoOwnsAndWhoCanWriteIt(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "apps.json")
	if err := WriteList(p, []App{{"alpha", testOID}}, -1, -1); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
	me := os.Geteuid()
	if apps, err := ReadList(p, me); err != nil || len(apps) != 1 {
		t.Fatalf("%v %v", apps, err)
	}
	if _, err := ReadList(p, me+1); err == nil {
		t.Error("read a list owned by someone else")
	}
	if err := os.Chmod(p, 0o660); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadList(p, me); err == nil {
		t.Error("read a list its group can write")
	}
	if err := os.Chmod(p, 0o602); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadList(p, me); err == nil {
		t.Error("read a list others can write")
	}
	if err := os.Chmod(p, 0o640); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(p, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadList(link, me); err == nil {
		t.Error("followed a link")
	}
	big := filepath.Join(dir, "big.json")
	if err := os.WriteFile(big, []byte(strings.Repeat(" ", maxListSize+1)), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadList(big, me); err == nil {
		t.Error("read an oversized list")
	}
	// Writing replaces the list whole, and leaves no temporary file.
	if err := WriteList(p, []App{{"beta", testOID2}}, -1, -1); err != nil {
		t.Fatal(err)
	}
	if apps, err := ReadList(p, me); err != nil || len(apps) != 1 || apps[0].Label != "beta" {
		t.Fatalf("%v %v", apps, err)
	}
	for _, e := range mustReadDir(t, dir) {
		if strings.HasPrefix(e, ".apps-") {
			t.Errorf("left %s behind", e)
		}
	}
	if err := WriteList(p, []App{{"Bad", testOID}}, -1, -1); err == nil {
		t.Error("wrote an invalid list")
	}
}

func mustReadDir(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names
}
