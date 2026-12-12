package request

import (
	"strings"
	"testing"
)

const (
	oid = "12345678-1234-1234-1234-1234567890ab"
	sum = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func body(blob, sha, extra string) string {
	return `{"blob":"` + blob + `","sha256":"` + sha + `"` + extra + `}`
}

func TestAccepts(t *testing.T) {
	d, err := ParseDeployment(strings.NewReader(body(oid+"/v1.2.3-"+sum+".tar.gz", sum, `,"env":{"APP_TENANT":"x y","ASPNETCORE_ENVIRONMENT":"Production"}`)), oid)
	if err != nil || d.Blob == "" || len(d.Env) != 2 {
		t.Fatalf("%v %+v", err, d)
	}
}

func TestRefuses(t *testing.T) {
	good := oid + "/v1-" + sum + ".tar.gz"
	other := "ffffffff-ffff-ffff-ffff-ffffffffffff"
	cases := map[string]string{
		"another namespace's prefix": body(other+"/v1-"+sum+".tar.gz", sum, ""),
		"prefix by substring":        body(oid+"x/v1-"+sum+".tar.gz", sum, ""),
		"path traversal":             body(oid+"/../"+other+"/v1-"+sum+".tar.gz", sum, ""),
		"nested path":                body(oid+"/a/v1-"+sum+".tar.gz", sum, ""),
		"leading dot name":           body(oid+"/.v1-"+sum+".tar.gz", sum, ""),
		"url":                        body("https://evil.example.com/x.tar.gz", sum, ""),
		"backslash":                  body(oid+"\\\\v1-"+sum+".tar.gz", sum, ""),
		"wrong extension":            body(oid+"/v1-"+sum+".sh", sum, ""),
		"query":                      body(oid+"/v1-"+sum+".tar.gz?sas=1", sum, ""),
		"sha not in blob name":       body(oid+"/v1.tar.gz", sum, ""),
		"short sha":                  body(good, sum[:63], ""),
		"uppercase sha":              body(good, strings.ToUpper(sum), ""),
		"non-hex sha":                body(good, strings.Repeat("g", 64), ""),
		"unknown field namespace":    body(good, sum, `,"namespace":"x"`),
		"unknown field command":      body(good, sum, `,"command":"rm -rf /"`),
		"unknown field restore":      body(good, sum, `,"restore":true`),
		"env key outside allow-list": body(good, sum, `,"env":{"PATH":"/x"}`),
		"env lowercase key":          body(good, sum, `,"env":{"app_x":"1"}`),
		"env reserved socket":        body(good, sum, `,"env":{"APP_SOCKET":"/x"}`),
		"env reserved urls":          body(good, sum, `,"env":{"ASPNETCORE_URLS":"http://0.0.0.0:80"}`),
		"env startup hooks":          body(good, sum, `,"env":{"DOTNET_STARTUP_HOOKS":"/x.dll"}`),
		"env newline value":          body(good, sum, `,"env":{"APP_X":"a\nb"}`),
		"env NUL value":              body(good, sum, `,"env":{"APP_X":"a\u0000b"}`),
		"env oversize value":         body(good, sum, `,"env":{"APP_X":"`+strings.Repeat("a", 1025)+`"}`),
		"trailing JSON":              body(good, sum, "") + `{}`,
		"duplicate-looking array":    `[` + body(good, sum, "") + `]`,
		"not json":                   "blob=x",
		"empty":                      "",
		"oversize":                   body(good, sum, `,"env":{"APP_X":"`+strings.Repeat("a", MaxBodyBytes)+`"}`),
	}
	for name, b := range cases {
		if _, err := ParseDeployment(strings.NewReader(b), oid); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	var many strings.Builder
	many.WriteString(`,"env":{`)
	for i := 0; i < 65; i++ {
		if i > 0 {
			many.WriteString(",")
		}
		many.WriteString(`"APP_K` + strings.Repeat("A", 1) + string(rune('A'+i%26)) + string(rune('A'+i/26)) + `":"1"`)
	}
	many.WriteString("}")
	if _, err := ParseDeployment(strings.NewReader(body(good, sum, many.String())), oid); err == nil {
		t.Error("too many env entries accepted")
	}
}

func TestLabels(t *testing.T) {
	for _, l := range []string{"web-a", "a1", "my-app", "a2345678901234567890123"} {
		if !ValidLabel(l) {
			t.Errorf("%q refused", l)
		}
	}
	for _, l := range []string{"", "a", "1abc", "Abc", "a_b", "a.b", "-ab", "union", "deploy", "www", "health", "a234567890123456789012345", "a/b", "ab\n", "public", "template0", "template1", "postgres", "union-fed"} {
		if ValidLabel(l) {
			t.Errorf("%q accepted", l)
		}
	}
}

func TestEnvKeysCaseAndReservedNames(t *testing.T) {
	ok := body(oid+"/v1-"+sum+".tar.gz", sum, `,"env":{"DOTNET_gcConcurrent":"0"}`)
	if _, err := ParseDeployment(strings.NewReader(ok), oid); err != nil {
		t.Fatalf("mixed-case runtime setting refused: %v", err)
	}
	// The platform's own variables stay reserved in any spelling (the .NET configuration reads names case-insensitively).
	for _, k := range []string{"APP_PUBLIC_URL", "APP_DATA", "APP_SOCKET", "APP_Socket", "ASPNETCORE_urls", "DOTNET_Startup_Hooks"} {
		b := body(oid+"/v1-"+sum+".tar.gz", sum, `,"env":{"`+k+`":"x"}`)
		if _, err := ParseDeployment(strings.NewReader(b), oid); err == nil {
			t.Errorf("%s accepted", k)
		}
	}
}
