package config

import (
	"strings"
	"testing"
)

func FuzzRead(f *testing.F) {
	f.Add("tenant=00000000-0000-0000-0000-000000000000\naudience-uri=api://x\naudience-id=00000000-0000-0000-0000-000000000000\nimages-url=https://example.com/images\ndomain=example.com\nidentity-client-id=00000000-0000-0000-0000-000000000000\nidentity-credential=/etc/union/identity.pem\n")
	f.Add("# c\n\ntenant=\nlisten=0.0.0.0:80\n")
	f.Add("=\n=x\na=b=c\n" + strings.Repeat("k=v\n", 50))
	f.Fuzz(func(t *testing.T, in string) {
		c, err := Read(strings.NewReader(in))
		if err != nil {
			return
		}
		// Whatever the text was, an accepted configuration is https, loopback-bound and well-formed.
		if !strings.HasPrefix(c.ImagesURL, "https://") || !strings.HasPrefix(c.Issuer, "https://") || !strings.HasPrefix(c.JWKSURL, "https://") {
			t.Fatalf("non-https endpoint accepted: %+v", c)
		}
		if !strings.HasPrefix(c.Listen, "127.0.0.1:") || len(c.Audiences) != 2 || !domainRE.MatchString(c.Domain) {
			t.Fatalf("%+v", c)
		}
		if !strings.HasPrefix(c.TokenURL, "https://") || !guidRE.MatchString(c.IdentityClientID) {
			t.Fatalf("identity: %+v", c)
		}
		if strings.ContainsAny(c.ImagesURL+c.Domain+c.Listen, " \t\r\n\"'\\") {
			t.Fatalf("whitespace or quoting in an accepted value: %+v", c)
		}
	})
}
