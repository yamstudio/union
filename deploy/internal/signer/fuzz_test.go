package signer

import (
	"strings"
	"testing"
)

// FuzzDecode: the app list is a file the signer takes as the truth about who may have a token. Whatever bytes it is given, an accepted
// list holds only valid, distinct entries, and encodes and decodes to itself.
func FuzzDecode(f *testing.F) {
	f.Add(`{"version":1,"apps":[{"label":"alpha","oid":"11111111-1111-4111-8111-111111111111"}]}`)
	f.Add(`{"version":1,"apps":[]}`)
	f.Add(`{"version":1,"apps":null}`)
	f.Add(`{"version":1,"apps":[{"label":"../x","oid":"y"}]}{"version":1}`)
	f.Add(`{"version":2,"apps":[],"extra":true}`)
	f.Fuzz(func(t *testing.T, in string) {
		apps, err := Decode([]byte(in))
		if err != nil {
			return
		}
		seen := map[string]bool{}
		for _, a := range apps {
			if a.valid() != nil || seen[a.Label] || seen[a.OID] || !strings.HasPrefix(SubjectPrefix+a.OID, "union:") {
				t.Fatalf("accepted a bad entry %+v in %q", a, in)
			}
			seen[a.Label], seen[a.OID] = true, true
			if _, err := Subject(a.OID); err != nil {
				t.Fatalf("an accepted object id makes no subject: %+v", a)
			}
		}
		enc, err := Encode(apps)
		if err != nil {
			t.Fatalf("an accepted list does not encode: %v", err)
		}
		again, err := Decode(enc)
		if err != nil || len(again) != len(apps) {
			t.Fatalf("the list does not survive a round trip: %v", err)
		}
	})
}

// FuzzReadIssuer: whatever the configuration says, an accepted issuer is one Mint will use, and is https.
func FuzzReadIssuer(f *testing.F) {
	f.Add("issuer=https://keys.example.net/issuer\n")
	f.Add("# c\nissuer=http://x\n")
	f.Add("issuer=https://a/b/\nissuer=https://a\n")
	f.Add("issuer=" + strings.Repeat("a", 300) + "\n")
	f.Fuzz(func(t *testing.T, in string) {
		iss, err := ReadIssuer(strings.NewReader(in))
		if err != nil {
			return
		}
		if ValidIssuer(iss) != nil || !strings.HasPrefix(iss, "https://") || strings.HasSuffix(iss, "/") || strings.ContainsAny(iss, " \t\r\n\"'\\") {
			t.Fatalf("accepted issuer %q from %q", iss, in)
		}
	})
}
