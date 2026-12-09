// This program is compiled for both image platforms by
// TestGuestBuildCertificates, and runs in its RUN steps.
package main

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"time"
)

func main() {
	switch os.Args[1] {
	case "verify":
		// Whether the system's roots trust a leaf certificate, and the
		// bundle that Node.js would read.
		data, err := os.ReadFile(os.Args[2])
		check(err)
		block, _ := pem.Decode(data)
		leaf, err := x509.ParseCertificate(block.Bytes)
		check(err)
		roots, err := x509.SystemCertPool()
		check(err)
		result := "trusted"
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "timmy.test"}); err != nil {
			result = "untrusted"
		}
		check(os.WriteFile(os.Args[3], []byte(result+"\n"+os.Getenv("NODE_EXTRA_CA_CERTS")+"\n"), 0644))
	case "copy":
		data, err := os.ReadFile(os.Args[2])
		check(err)
		check(os.MkdirAll(filepath.Dir(os.Args[3]), 0755))
		check(os.WriteFile(os.Args[3], data, 0644))
	case "rewrite":
		// A new file in the place of the old, as update-ca-certificates
		// writes a bundle.
		data, err := os.ReadFile(os.Args[2])
		check(err)
		check(os.WriteFile(os.Args[2]+".new", data, 0644))
		check(os.Rename(os.Args[2]+".new", os.Args[2]))
	case "touch":
		t := time.Date(2025, 3, 4, 5, 6, 7, 123456789, time.UTC)
		check(os.Chtimes(os.Args[2], t, t))
	default:
		panic("unknown command " + os.Args[1])
	}
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}
