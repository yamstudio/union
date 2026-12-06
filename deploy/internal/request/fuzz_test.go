package request

import (
	"strings"
	"testing"
)

func FuzzParseDeployment(f *testing.F) {
	f.Add(body(oid+"/v1-"+sum+".tar.gz", sum, `,"env":{"APP_X":"1"}`))
	f.Add(`{"blob":"","sha256":""}`)
	f.Add(`{"blob":"` + oid + `/../x-` + sum + `.tar.gz","sha256":"` + sum + `"}`)
	f.Add(`{"blob":1}{"blob":2}`)
	f.Fuzz(func(t *testing.T, in string) {
		d, err := ParseDeployment(strings.NewReader(in), oid)
		if err != nil {
			return
		}
		// Accepted means: the blob is under the caller's own prefix and carries the hash, and Validate agrees (the helper repeats it).
		if !strings.HasPrefix(d.Blob, oid+"/") || !strings.Contains(d.Blob, d.SHA256) || strings.Contains(d.Blob, "..") || strings.ContainsAny(d.Blob, "\x00\\ \n") {
			t.Fatalf("accepted a blob outside the caller's prefix or malformed: %q", d.Blob)
		}
		if err := Validate(d, oid); err != nil {
			t.Fatalf("parser accepted what Validate refuses: %v", err)
		}
		for k := range d.Env {
			if reservedEnv[k] {
				t.Fatalf("reserved variable accepted: %s", k)
			}
		}
		if len(in) > MaxBodyBytes {
			t.Fatal("oversized body accepted")
		}
	})
}
