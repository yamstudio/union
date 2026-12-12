package signer

import (
	"strings"
	"testing"
)

func TestReadIssuer(t *testing.T) {
	got, err := ReadIssuer(strings.NewReader("# managed by union converge: no secrets\n\nissuer=" + testIssuer + "\n"))
	if err != nil || got != testIssuer {
		t.Fatalf("%q %v", got, err)
	}
	for name, doc := range map[string]string{
		"empty":          "",
		"no issuer":      "# only a comment\n",
		"http":           "issuer=http://keys.example.net/i\n",
		"trailing slash": "issuer=" + testIssuer + "/\n",
		"unknown key":    "issuer=" + testIssuer + "\nlifetime=24h\n",
		"duplicate":      "issuer=" + testIssuer + "\nissuer=" + testIssuer + "\n",
		"no equals":      "issuer\n",
	} {
		if _, err := ReadIssuer(strings.NewReader(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
