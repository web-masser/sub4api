// Command cursor-cloud is an optional native client for an operator's own Cursor account.
// It is not a server, has no access to gateway credentials and is not linked into the gateway.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	list := flag.Bool("list", false, "list documented native Cursor operations (no key needed)")
	data := flag.String("json", "", "read request JSON from this file, or - for stdin")
	resume := flag.String("last-event-id", "", "resume a Cursor SSE stream")
	timeout := flag.Duration("timeout", 10*time.Minute, "overall request deadline")
	flag.Parse()
	if *list {
		for _, op := range cursorcloud.Operations() {
			fmt.Printf("%-16s %s\n", op.Methods, op.Path)
		}
		return nil
	}
	if flag.NArg() != 2 || *timeout <= 0 {
		return errors.New("usage: cursor-cloud [-json FILE|-] [-last-event-id ID] METHOD '/v1/path?query'; use -list for operations")
	}
	httpClient := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	c, err := cursorcloud.NewClient(httpClient.Do, os.Getenv("CURSOR_API_KEY"))
	if err != nil {
		return err
	}
	var body []byte
	if *data != "" {
		var r io.Reader = os.Stdin
		if *data != "-" {
			f, err := os.Open(*data)
			if err != nil {
				return err
			}
			defer f.Close()
			r = f
		}
		const limit = 110 << 20 // admits five 15 MiB images encoded as JSON/base64
		body, err = io.ReadAll(io.LimitReader(r, limit+1))
		if err != nil {
			return err
		}
		if len(body) > limit {
			return errors.New("request JSON exceeds size limit")
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	resp, err := c.Native(ctx, strings.ToUpper(flag.Arg(0)), flag.Arg(1), body, *resume)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(os.Stdout, resp.Body)
	return err
}
