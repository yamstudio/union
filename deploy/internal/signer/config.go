package signer

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ReadIssuer reads the signer's configuration file: plain key=value lines, written by converge from a value the owner supplies at
// converge time. It holds no secret, and the one key is `issuer`, the address where the owner publishes the public key. Unknown or
// repeated keys, and an issuer that is not valid, refuse the file, and the service does not start.
func ReadIssuer(r io.Reader) (string, error) {
	kv := map[string]string{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		ln := strings.TrimSpace(sc.Text())
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		k, v, ok := strings.Cut(ln, "=")
		if !ok || k == "" {
			return "", errors.New("signer config: malformed line")
		}
		if k != "issuer" {
			return "", fmt.Errorf("signer config: unknown key %s", k)
		}
		if _, dup := kv[k]; dup {
			return "", errors.New("signer config: duplicate issuer")
		}
		kv[k] = v
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	if err := ValidIssuer(kv["issuer"]); err != nil {
		return "", errors.New("signer config: issuer")
	}
	return kv["issuer"], nil
}
