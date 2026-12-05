// Command vendorcore generates the embedded upstream scorer asset. It is a
// maintainer tool, not part of the server build or the bank update path.
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"
)

const (
	source = "https://raw.githubusercontent.com/xqy2006/ModelTrace/09a0ae5009d943aa6cb5dd3c914b83b7e70826ac/static/fingerprint-core.js"
	digest = "41d2db86d6a9cf6b1e8a4b6e57bf334279babcd2cecfd9c4800fe3e7a8bf72f8"
)

func main() {
	var input io.Reader
	if len(os.Args) == 2 && os.Args[1] == "-base64-stdin" {
		input = base64.NewDecoder(base64.StdEncoding, os.Stdin)
	} else {
		client := &http.Client{Timeout: 45 * time.Second}
		res, err := client.Get(source)
		if err != nil {
			log.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			log.Fatal(res.Status)
		}
		input = res.Body
	}
	b, err := io.ReadAll(io.LimitReader(input, 1<<20))
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(b)) != digest {
		log.Fatal("could not verify upstream scorer")
	}
	var out bytes.Buffer
	w, err := gzip.NewWriterLevel(&out, gzip.BestCompression)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := w.Write(b); err != nil {
		log.Fatal(err)
	}
	if err := w.Close(); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile("modeltrace/fingerprint-core.js.gz", out.Bytes(), 0644); err != nil {
		log.Fatal(err)
	}
}
